// sender：Go 下单进程（2026-10-15 第 3 步）。
// Python trader 仍负责 策略/记账/风控/撤单/结算；只把"构造订单 → EIP-712 签名 → POST /v1/orders"交给本进程，
// 省掉 Python 签名（中位约 14ms）和 requests 开销，并用 HTTP/2 长连接 + 定时保温。
// 协议：Unix socket，每行一个 JSON 请求、一行 JSON 响应（同一连接内串行）。
//   {"op":"buy","token":"…","price2":57,"qty2":877,"fee_bps":200,"ttl_s":125,"post_only":false,"fill_or_kill":false,"neg":false,"yb":false}
//     fill_or_kill：true → 提交体 strategy=MARKET、isFillOrKill=true、isMinAmountOut=true（平台只允许 MARKET 单 FOK：
//     "fill-or-kill is only supported for MARKET orders"）；签名里的 makerAmount/takerAmount 锁定最差均价 = price。
//     缺省 false = 原行为（LIMIT）；与 post_only 同时为 true 时拒绝（不回落 Python）
//     → {"ok":true,"data":{orderId,orderHash,…},"maker_amount":"…","taker_amount":"…","sign_us":…,"post_ms":…,"reused":true}
//     → {"ok":false,"status":400,"body":{…}}（HTTP 错误）/ {"ok":false,"status":0,"err":"…"}（网络错误：订单状态未知，由 Python 按哈希查单）
//   {"op":"build", 同上 + "salt":"123","exp":1792000000}（只构造签名、不提交：对拍测试用）
//   {"op":"ping"}（GET /v1/auth/message，测网络耗时，不交易）
// 只支持 非 neg-risk、非 yield-bearing 市场（BTC 5m 当前均为 false）；否则返回错误，由 Python 走原路径。
// 环境变量：PREDICT_API_KEY、PF_PK（包装脚本从 SSM 读取，不打印）。
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"pfexec/predict"
)

var (
	sockPath  = flag.String("sock", "/opt/pf/live/send.sock", "监听的 Unix socket")
	keepalive = flag.Duration("keepalive", 5*time.Second, "空闲超过此时长发一次轻量 GET 保温（0 关闭）")
	dryPost   = flag.Bool("dry", false, "buy 也只构造签名、不提交（测试用）")
	// 2026-10-26：Cloudflare 偶尔把整条长连接分到慢线路（恒定 ~157ms）→ 多条独立连接测速选最快，慢线路重拨
	lanes   = flag.Int("lanes", 1, "独立连接条数；>1 时定时测速、下单走中位耗时最小的一条（1 = 原单连接行为）")
	probe   = flag.Duration("probe", 2*time.Second, "lanes>1 时每轮测速间隔（每轮每条线路一次 GET，注意 2000 次/分钟限流）")
	slowMs  = flag.Float64("slow_ms", 80, "线路中位耗时超过此值且比最快一条慢 ≥ slow_gap_ms 时重拨")
	slowGap = flag.Float64("slow_gap_ms", 40, "见 slow_ms")
)

type req struct {
	Op       string `json:"op"`
	Token    string `json:"token"`
	Price2   int64  `json:"price2"`
	Qty2     int64  `json:"qty2"`
	FeeBps   int64  `json:"fee_bps"`
	TTL      int64  `json:"ttl_s"`
	PostOnly bool   `json:"post_only"`
	FOK      bool   `json:"fill_or_kill"`
	Market   bool   `json:"market"`         // 2026-10-24 实测：MARKET 但不 FOK
	MinOut   bool   `json:"min_amount_out"` // 2026-10-24 实测：isMinAmountOut
	Neg      bool   `json:"neg"`
	YB       bool   `json:"yb"`
	Salt     string `json:"salt"`
	Exp      int64  `json:"exp"`
}

type server struct {
	c        *predict.Client
	mu       sync.Mutex // JWT 刷新
	lastUse  atomic.Int64
}

// do 发一个请求，返回 解析后的 JSON、HTTP 状态、耗时、连接是否复用。401 时重新认证一次。
func (s *server) do(method, path string, body any, auth bool) (map[string]any, int, float64, bool, error) {
	for attempt := 0; attempt < 2; attempt++ {
		var reused bool
		t0 := time.Now()
		m, st, err := s.c.DoTrace(method, path, body, auth, &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused }})
		ms := float64(time.Since(t0).Microseconds()) / 1e3
		s.lastUse.Store(time.Now().UnixNano())
		if st == http.StatusUnauthorized && auth && attempt == 0 {
			s.mu.Lock()
			aerr := s.c.Auth()
			s.mu.Unlock()
			if aerr != nil {
				return m, st, ms, reused, aerr
			}
			continue
		}
		return m, st, ms, reused, err
	}
	return nil, 0, 0, false, fmt.Errorf("unreachable")
}

func (s *server) handle(r req) map[string]any {
	switch r.Op {
	case "ping":
		_, st, ms, reused, err := s.do("GET", "/v1/auth/message", nil, false)
		if err != nil {
			return map[string]any{"ok": false, "status": st, "err": err.Error()}
		}
		return map[string]any{"ok": true, "ms": ms, "reused": reused}
	case "buy", "build":
		if r.Neg || r.YB {
			return map[string]any{"ok": false, "status": 0, "err": "unsupported market (neg/yb)", "unsupported": true}
		}
		if r.Token == "" || r.Price2 <= 0 || r.Price2 >= 100 || r.Qty2 <= 0 || r.TTL <= 0 {
			return map[string]any{"ok": false, "status": 0, "err": "bad request", "unsupported": true}
		}
		if (r.FOK || r.Market) && r.PostOnly { // 互斥：返回 unsupported=false，Python 不得改走自身路径重发
			return map[string]any{"ok": false, "status": 0, "err": "fill_or_kill 与 post_only 不能同时为 true"}
		}
		t0 := time.Now()
		var o *predict.SignedOrder
		var err error
		if r.Op == "build" {
			salt, ok := new(big.Int).SetString(r.Salt, 10)
			if !ok {
				return map[string]any{"ok": false, "status": 0, "err": "bad salt", "unsupported": true}
			}
			o, err = s.c.BuildBuyAt(r.Token, r.Price2, r.Qty2, r.FeeBps, salt, r.Exp, r.PostOnly)
		} else {
			o, err = s.c.BuildBuy(r.Token, r.Price2, r.Qty2, r.FeeBps, time.Duration(r.TTL)*time.Second, r.PostOnly)
		}
		if err != nil {
			return map[string]any{"ok": false, "status": 0, "err": err.Error(), "unsupported": true}
		}
		if r.FOK || r.Market {
			o.SetMarket()
		}
		if r.FOK { // 2026-10-24 实测：MARKET+FOK 不带 isMinAmountOut 会被取消（档位有量也取消）；带上则按 ≤price 全额成交
			o.SetFillOrKill(true)
			o.SetMinAmountOut(true)
		}
		if r.MinOut {
			o.SetMinAmountOut(true)
		}
		signUs := time.Since(t0).Microseconds()
		ord := o.Body["data"].(map[string]any)["order"].(map[string]any)
		out := map[string]any{"maker_amount": ord["makerAmount"], "taker_amount": ord["takerAmount"], "hash": o.Hash, "sign_us": signUs}
		if r.Op == "build" || *dryPost {
			out["ok"] = true; out["body"] = o.Body; out["dry"] = true
			return out
		}
		m, st, ms, reused, err := s.do("POST", "/v1/orders", o.Body, true)
		out["post_ms"] = ms; out["reused"] = reused; out["status"] = st
		if err != nil {
			out["ok"] = false
			if m != nil {
				out["body"] = m
			} else {
				out["err"] = err.Error() // 网络错误：订单是否已被接受未知 → Python 按 hash 查单
			}
			return out
		}
		d, _ := m["data"].(map[string]any)
		if d == nil {
			d = map[string]any{}
		}
		if _, ok := d["orderHash"]; !ok {
			d["orderHash"] = o.Hash
		}
		out["ok"] = true; out["data"] = d
		return out
	}
	return map[string]any{"ok": false, "status": 0, "err": "unknown op", "unsupported": true}
}

func (s *server) serve(conn net.Conn) {
	defer conn.Close()
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	w := bufio.NewWriter(conn)
	for sc.Scan() {
		var r req
		var resp map[string]any
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			resp = map[string]any{"ok": false, "status": 0, "err": "bad json", "unsupported": true}
		} else {
			resp = s.handle(r)
		}
		b, _ := json.Marshal(resp)
		w.Write(b); w.WriteByte('\n'); w.Flush()
	}
}

// probeLanes 每 probe 一轮：逐条 GET 测速 → 选中位数最小的线路下单；非当前线路持续偏慢则重拨并预热（握手耗时不计入）。
// 连续 3 次测速失败也重拨。每 5 分钟打一行各线路中位耗时。
func probeLanes(c *predict.Client) {
	n := make([]int, len(c.Lanes))
	fails := make([]int, len(c.Lanes))
	lastLog := time.Now()
	for range time.Tick(*probe) {
		for i := range c.Lanes {
			ms, err := c.PingLane(i)
			if err != nil {
				fails[i]++
				continue
			}
			fails[i] = 0
			c.Lanes[i].Observe(ms, 15)
			n[i]++
		}
		best := c.Reselect()
		bm := c.Lanes[best].Median()
		for i, l := range c.Lanes {
			if i == best {
				continue
			}
			m := l.Median()
			slow := n[i] >= 5 && m > *slowMs && m-bm >= *slowGap
			if slow || fails[i] >= 3 {
				log.Printf("lane %d 重拨：中位 %.1fms（最快 lane %d %.1fms）失败 %d 次", i, m, best, bm, fails[i])
				l.Redial()
				n[i], fails[i] = 0, 0
				c.PingLane(i) // 预热新连接，握手耗时不计入
			}
		}
		if time.Since(lastLog) >= 5*time.Minute {
			lastLog = time.Now()
			meds := make([]string, len(c.Lanes))
			for i, l := range c.Lanes {
				meds[i] = fmt.Sprintf("%.1f/r%d", l.Median(), l.Redials.Load())
			}
			log.Printf("lanes 当前 %d 中位ms/重拨次数 %s", best, strings.Join(meds, " "))
		}
	}
}

func main() {
	flag.Parse()
	key, pk := os.Getenv("PREDICT_API_KEY"), os.Getenv("PF_PK")
	if key == "" || pk == "" {
		log.Fatal("缺少 PREDICT_API_KEY / PF_PK")
	}
	c, err := predict.NewClient(key, pk)
	if err != nil {
		log.Fatal("私钥解析失败")
	}
	if err := c.Auth(); err != nil {
		log.Fatal("认证失败: ", err)
	}
	s := &server{c: c}
	s.lastUse.Store(time.Now().UnixNano())
	c.SetLanes(*lanes)
	if len(c.Lanes) > 1 {
		go probeLanes(c) // 测速同时起保温作用，不再单独保温
	} else if *keepalive > 0 {
		go func() {
			for range time.Tick(time.Second) {
				if time.Since(time.Unix(0, s.lastUse.Load())) >= *keepalive {
					s.do("GET", "/v1/auth/message", nil, false)
				}
			}
		}()
	}
	if strings.HasPrefix(*sockPath, "/") {
		os.Remove(*sockPath)
	}
	ln, err := net.Listen("unix", *sockPath)
	if err != nil {
		log.Fatal(err)
	}
	os.Chmod(*sockPath, 0o600)
	log.Printf("sender 就绪 %s（dry=%v keepalive=%v lanes=%d）", *sockPath, *dryPost, *keepalive, *lanes)
	for {
		conn, err := ln.Accept()
		if err != nil {
			continue
		}
		go s.serve(conn)
	}
}
