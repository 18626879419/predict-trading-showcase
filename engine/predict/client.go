// Package predict 是 predict.fun REST 客户端：长连接（HTTP/2 + 保活）、JWT 认证、市场信息、下单/撤单。
package predict

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptrace"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"

	"pfexec/eip712"
)

const Base = "https://api.predict.fun"

// Lane 是一条独立连接（独立 Transport → 独立 HTTP/2 长连接）。2026-10-26：Cloudflare 偶尔把整条连接分到慢线路（恒定 ~157ms），多条测速选最快。
type Lane struct {
	HTTP    *http.Client
	tr      *http.Transport
	mu      sync.Mutex
	rtt     []float64    // 最近若干次保温 GET 耗时（ms）
	med     atomic.Int64 // 中位数 ×1000（μs）；0 = 尚无数据
	Redials atomic.Int64
}

type Client struct {
	Key     string // API key（从环境变量读取，不打印）
	Priv    *secp256k1.PrivateKey
	Addr    [20]byte
	AddrHex string
	JWT     string
	HTTP    *http.Client
	Lanes   []*Lane      // 多条独立连接（测速选路）；为空 = 只用 HTTP 单连接
	cur     atomic.Int32 // 当前选用的线路下标
	Domain  [32]byte
	mu      sync.Mutex
}

// newTransport 新建一条独立长连接的 Transport（每条 lane 一条，不共享连接池）。
func newTransport() *http.Transport {
	return &http.Transport{
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     10 * time.Minute,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
	}
}

func NewClient(apiKey, privHex string) (*Client, error) {
	pk, err := eip712.ParsePriv(privHex)
	if err != nil {
		return nil, err
	}
	pub := pk.PubKey().SerializeUncompressed()[1:]
	h := sha3.NewLegacyKeccak256(); h.Write(pub)
	var a [20]byte
	copy(a[:], h.Sum(nil)[12:])
	tr := newTransport()
	vc, _ := eip712.ParseAddr(eip712.CTFExchange)
	return &Client{Key: apiKey, Priv: pk, Addr: a, AddrHex: checksum(a), HTTP: &http.Client{Transport: tr, Timeout: 10 * time.Second},
		Domain: eip712.DomainSeparator(eip712.ChainIDBNB, vc)}, nil
}

// SetLanes 建立 n 条独立连接（n<=1 什么都不做，保持单连接原行为）。
func (c *Client) SetLanes(n int) {
	if n <= 1 {
		return
	}
	c.Lanes = make([]*Lane, n)
	for i := range c.Lanes {
		tr := newTransport()
		c.Lanes[i] = &Lane{HTTP: &http.Client{Transport: tr, Timeout: 10 * time.Second}, tr: tr}
	}
	c.cur.Store(0)
}

// pick 返回当前选用的线路（未设 lane 时退回单连接）。
func (c *Client) pick() *http.Client {
	if len(c.Lanes) == 0 {
		return c.HTTP
	}
	return c.Lanes[c.cur.Load()].HTTP
}

// Observe 记录一次保温 GET 耗时（ms），保留最近 keep 条并更新中位数。
func (l *Lane) Observe(ms float64, keep int) {
	l.mu.Lock()
	l.rtt = append(l.rtt, ms)
	if keep > 0 && len(l.rtt) > keep {
		l.rtt = l.rtt[len(l.rtt)-keep:]
	}
	s := append([]float64{}, l.rtt...)
	l.mu.Unlock()
	sort.Float64s(s)
	var med float64
	if n := len(s); n > 0 {
		med = s[n/2]
		if n%2 == 0 {
			med = (s[n/2-1] + s[n/2]) / 2
		}
	}
	l.med.Store(int64(med * 1000))
}

// Median 返回该线路最近的中位耗时（ms）；0 = 尚无数据。
func (l *Lane) Median() float64 { return float64(l.med.Load()) / 1000 }

// Redial 关闭空闲连接，下次请求重新拨号（可能分到别的线路）。
func (l *Lane) Redial() {
	l.tr.CloseIdleConnections()
	l.mu.Lock()
	l.rtt = nil
	l.mu.Unlock()
	l.med.Store(0)
	l.Redials.Add(1)
}

// PingLane 对第 i 条线路发一次轻量 GET（同 DoTrace 的 header，无 auth），返回耗时 ms。
func (c *Client) PingLane(i int) (float64, error) {
	if i < 0 || i >= len(c.Lanes) {
		return 0, fmt.Errorf("bad lane %d", i)
	}
	req, _ := http.NewRequest("GET", Base+"/v1/auth/message", nil)
	req.Header.Set("x-api-key", c.Key)
	req.Header.Set("user-agent", "pf-exec/1.0")
	t0 := time.Now()
	resp, err := c.Lanes[i].HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	ms := float64(time.Since(t0).Microseconds()) / 1e3
	if resp.StatusCode >= 400 {
		return ms, fmt.Errorf("lane %d HTTP %d", i, resp.StatusCode)
	}
	return ms, nil
}

// Reselect 在各线路中选实测中位数最小的一条，存入 cur 并返回下标；都没有数据则保持当前 cur。
func (c *Client) Reselect() int {
	best, bestMed := -1, 0.0
	for i, l := range c.Lanes {
		m := l.Median()
		if m <= 0 {
			continue
		}
		if best < 0 || m < bestMed {
			best, bestMed = i, m
		}
	}
	if best >= 0 {
		c.cur.Store(int32(best))
		return best
	}
	return int(c.cur.Load())
}

func checksum(a [20]byte) string { // EIP-55
	hexs := hex.EncodeToString(a[:])
	h := sha3.NewLegacyKeccak256(); h.Write([]byte(hexs))
	d := h.Sum(nil)
	out := []byte("0x")
	for i, c := range []byte(hexs) {
		if c >= 'a' && c <= 'f' && (d[i/2]>>(4*(1-uint(i%2))))&0xf >= 8 {
			c -= 32
		}
		out = append(out, c)
	}
	return string(out)
}

func (c *Client) Do(method, path string, body any, auth bool) (map[string]any, int, error) {
	return c.DoTrace(method, path, body, auth, nil)
}

// DoTrace 同 Do，可附带 httptrace（2026-10-15：sender 记录连接是否复用）。
func (c *Client) DoTrace(method, path string, body any, auth bool, tr *httptrace.ClientTrace) (map[string]any, int, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, Base+path, rd)
	if tr != nil {
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), tr))
	}
	req.Header.Set("x-api-key", c.Key)
	req.Header.Set("content-type", "application/json")
	req.Header.Set("user-agent", "pf-exec/1.0")
	if auth {
		req.Header.Set("Authorization", "Bearer "+c.JWT)
	}
	resp, err := c.pick().Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if resp.StatusCode >= 400 {
		return m, resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(raw[:min(len(raw), 300)]))
	}
	return m, resp.StatusCode, nil
}

// personalSign：EIP-191 personal_sign，用于 JWT 认证。
func (c *Client) personalSign(msg string) string {
	h := sha3.NewLegacyKeccak256()
	h.Write([]byte("\x19Ethereum Signed Message:\n" + strconv.Itoa(len(msg)) + msg))
	var d [32]byte
	copy(d[:], h.Sum(nil))
	compact := ecdsa.SignCompact(c.Priv, d[:], false)
	sig := append(append([]byte{}, compact[1:]...), compact[0])
	return "0x" + hex.EncodeToString(sig)
}

func (c *Client) Auth() error {
	m, _, err := c.Do("GET", "/v1/auth/message", nil, false)
	if err != nil {
		return err
	}
	msg := m["data"].(map[string]any)["message"].(string)
	r, _, err := c.Do("POST", "/v1/auth", map[string]any{"signer": c.AddrHex, "message": msg, "signature": c.personalSign(msg)}, false)
	if err != nil {
		return err
	}
	c.JWT = r["data"].(map[string]any)["token"].(string)
	return nil
}

type Market struct {
	ID         int64
	FeeBps     int64
	Tokens     map[int]string // indexSet → onChainId
	Neg, YB    bool
	StartPrice float64        // variantData.startPrice（窗口开盘价，Python exchange.market 同源）；窗口刚开始时可能为 0，需重查
}

func (c *Client) MarketBySlug(slug string) (*Market, error) {
	m, _, err := c.Do("GET", "/v1/categories/"+slug, nil, false)
	if err != nil {
		return nil, err
	}
	ms := m["data"].(map[string]any)["markets"].([]any)
	if len(ms) == 0 {
		return nil, fmt.Errorf("no market for %s", slug)
	}
	return c.MarketByID(int64(ms[0].(map[string]any)["id"].(float64)))
}

// MarketByID：市场详情（手续费、两边 tokenId、开盘价）。
func (c *Client) MarketByID(id int64) (*Market, error) {
	d, _, err := c.Do("GET", fmt.Sprintf("/v1/markets/%d", id), nil, false)
	if err != nil {
		return nil, err
	}
	x, ok := d["data"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("bad market %d", id)
	}
	mk := &Market{ID: id, FeeBps: int64(x["feeRateBps"].(float64)), Tokens: map[int]string{}, Neg: x["isNegRisk"].(bool), YB: x["isYieldBearing"].(bool)}
	for _, o := range x["outcomes"].([]any) {
		om := o.(map[string]any)
		mk.Tokens[int(om["indexSet"].(float64))] = om["onChainId"].(string)
	}
	if vd, ok := x["variantData"].(map[string]any); ok {
		mk.StartPrice = numAny(vd["startPrice"])
	}
	return mk, nil
}

// numAny：接口里数字可能是 JSON 数字也可能是字符串。
func numAny(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}

// SignedOrder 是可直接提交的订单（预签名池中保存的也是它）。
type SignedOrder struct {
	Body       map[string]any
	Hash       string
	Price, Qty string
}

// BuildBuy 构造并签名一笔限价买单（price、qty 以 1e-2 为单位：price 57 = 0.57，qty 877 = 8.77 份）。
// 金额计算与 predict-sdk get_limit_order_amounts（BUY）一致：makerAmount = price×qty/1e18，takerAmount = qty。
func (c *Client) BuildBuy(tokenID string, price2, qty2 int64, feeBps int64, ttl time.Duration, postOnly bool) (*SignedOrder, error) {
	var sb [8]byte
	_, _ = rand.Read(sb[:])
	salt := new(big.Int).SetUint64(uint64(sb[0])<<24 | uint64(sb[1])<<16 | uint64(sb[2])<<8 | uint64(sb[3])) // 与 SDK 相同量级的随机 salt
	return c.BuildBuyAt(tokenID, price2, qty2, feeBps, salt, time.Now().Add(ttl).Unix(), postOnly)
}

// BuildBuyAt 同 BuildBuy，但 salt、过期时间由调用方给定（2026-10-15：供 sender 的对拍测试使用）。
func (c *Client) BuildBuyAt(tokenID string, price2, qty2 int64, feeBps int64, salt *big.Int, expUnix int64, postOnly bool) (*SignedOrder, error) {
	e16 := new(big.Int).Exp(big.NewInt(10), big.NewInt(16), nil)
	priceW := new(big.Int).Mul(big.NewInt(price2), e16)
	qtyW := new(big.Int).Mul(big.NewInt(qty2), e16)
	maker := new(big.Int).Div(new(big.Int).Mul(priceW, qtyW), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
	tok, ok := new(big.Int).SetString(tokenID, 10)
	if !ok {
		return nil, fmt.Errorf("bad token")
	}
	exp := big.NewInt(expUnix)
	o := &eip712.Order{Salt: salt, Maker: c.Addr, Signer: c.Addr, TokenID: tok, MakerAmount: maker, TakerAmount: qtyW,
		Expiration: exp, Nonce: big.NewInt(0), FeeRateBps: big.NewInt(feeBps), Side: 0, SignatureType: 0}
	d := eip712.Digest(c.Domain, o)
	sig := eip712.Sign(c.Priv, d)
	h := "0x" + hex.EncodeToString(d[:])
	body := map[string]any{"data": map[string]any{
		"order": map[string]any{"hash": h, "salt": salt.String(), "maker": c.AddrHex, "signer": c.AddrHex,
			"taker": "0x0000000000000000000000000000000000000000", "tokenId": tokenID, "makerAmount": maker.String(),
			"takerAmount": qtyW.String(), "expiration": exp.Int64(), "nonce": "0", "feeRateBps": strconv.FormatInt(feeBps, 10),
			"side": 0, "signatureType": 0, "signature": "0x" + hex.EncodeToString(sig[:])},
		"pricePerShare": priceW.String(), "strategy": "LIMIT", "isFillOrKill": false, "isPostOnly": postOnly}}
	return &SignedOrder{Body: body, Hash: h, Price: priceW.String(), Qty: qtyW.String()}, nil
}

// SetFillOrKill 设置提交体的 isFillOrKill。该字段不在 EIP-712 签名范围内，
// 只影响撮合方式：true = 不能立即全部成交就整单取消（不留挂单）。与 isPostOnly 互斥，由调用方保证。
func (o *SignedOrder) SetFillOrKill(v bool) { o.Body["data"].(map[string]any)["isFillOrKill"] = v }

// SetMarket 把提交体 strategy 改为 MARKET（2026-10-24：平台只允许 MARKET 单 fill-or-kill）。签名不变：
// makerAmount = price×qty（最多付出）、takerAmount = qty（至少拿到）由签名锁定，等价于"均价 ≤ price 才成交"。
func (o *SignedOrder) SetMarket() { o.Body["data"].(map[string]any)["strategy"] = "MARKET" }

// SetMinAmountOut 设置提交体 isMinAmountOut（SDK 推荐的 MARKET 买单模式；2026-10-24 实测用）。
func (o *SignedOrder) SetMinAmountOut(v bool) { o.Body["data"].(map[string]any)["isMinAmountOut"] = v }

func (c *Client) Post(o *SignedOrder) (map[string]any, error) {
	m, _, err := c.Do("POST", "/v1/orders", o.Body, true)
	return m, err
}

func (c *Client) Cancel(ids ...string) (map[string]any, error) {
	m, _, err := c.Do("POST", "/v1/orders/remove", map[string]any{"data": map[string]any{"ids": ids}}, true)
	return m, err
}

// KeepAlive 定时发轻量请求，避免长连接因空闲被关闭（重新握手要几十 ms）。
func (c *Client) KeepAlive(every time.Duration, stop <-chan struct{}) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			_, _, _ = c.Do("GET", "/v1/auth/message", nil, false)
		}
	}
}
