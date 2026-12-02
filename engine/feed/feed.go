// Package feed：Binance bookTicker（中间价 + 15s 历史 + 1s 采样实现波动率）与 predict 盘口 websocket。
package feed

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

func NowMs() float64 { return float64(time.Now().UnixNano()) / 1e6 }

// ---------------- Binance ----------------

type Binance struct {
	mu      sync.RWMutex
	hist    []pt // 最近 15s（本机毫秒, mid）
	sec     map[int64]float64
	Mid     float64
	T       float64
	Updates chan struct{}
	URL     string         // 空 = 现货 bookTicker；永续用 PerpURL
	Rec     *HourlyRec     // 非空：逐条记录 本机ms,事件ms,买一,卖一（gzip，按小时滚动）
}

const SpotURL = "wss://stream.binance.com:9443/ws/btcusdt@bookTicker"
const PerpURL = "wss://fstream.binance.com/ws/btcusdt@bookTicker"
type pt struct{ t, p float64 }

func NewBinance() *Binance { return &Binance{sec: map[int64]float64{}, Updates: make(chan struct{}, 1)} }

// NewBinancePerp：U 本位永续 BTCUSDT bookTicker（fstream）。
func NewBinancePerp() *Binance { b := NewBinance(); b.URL = PerpURL; return b }

// Warm：用 REST 1s K 线预热波动率。
func (b *Binance) Warm() error {
	r, err := http.Get("https://api.binance.com/api/v3/klines?symbol=BTCUSDT&interval=1s&limit=1000")
	if err != nil { return err }
	defer r.Body.Close()
	var k [][]any
	if err := json.NewDecoder(r.Body).Decode(&k); err != nil { return err }
	b.mu.Lock(); defer b.mu.Unlock()
	for _, x := range k {
		c, _ := strconv.ParseFloat(x[4].(string), 64)
		b.sec[int64(x[0].(float64))/1000] = c
	}
	return nil
}

func (b *Binance) Run() {
	for {
		url := b.URL
		if url == "" { url = SpotURL }
		c, _, err := websocket.DefaultDialer.Dial(url, nil)
		if err != nil { time.Sleep(time.Second); continue }
		for {
			_, msg, err := c.ReadMessage()
			if err != nil { break }
			t := NowMs()
			var d bookTicker
			if json.Unmarshal(msg, &d) != nil { continue }
			bb, _ := strconv.ParseFloat(d.B, 64); aa, _ := strconv.ParseFloat(d.A, 64)
			if bb <= 0 || aa <= 0 { continue }
			if b.Rec != nil { b.Rec.Line(t, "%.0f,%d,%s,%s\n", t, d.E, d.B, d.A) }
			mid := (bb + aa) / 2
			b.mu.Lock()
			b.Mid, b.T = mid, t
			b.hist = append(b.hist, pt{t, mid})
			for len(b.hist) > 0 && t-b.hist[0].t > 15000 { b.hist = b.hist[1:] }
			b.sec[int64(t/1000)] = mid
			b.mu.Unlock()
			select { case b.Updates <- struct{}{}: default: }
		}
		c.Close(); time.Sleep(time.Second)
	}
}

// bookTicker：现货 {u,s,b,B,a,A}；永续另有 {e,E,T}。Go 解析 JSON 不区分大小写，大小写不同的同名字段必须各自声明，
// 否则 "e"(字符串) 会被塞进 E(整数) 导致整条解析失败。
type bookTicker struct {
	B  string `json:"b"`; BQ string `json:"B"`; A string `json:"a"`; AQ string `json:"A"`
	Ev string `json:"e"`; E int64 `json:"E"`; TT int64 `json:"T"`
}

// Last：最新中间价与本机收到时间。
func (b *Binance) Last() (float64, float64) { b.mu.RLock(); defer b.mu.RUnlock(); return b.Mid, b.T }

// At：t 时刻之前最近的中间价；超出历史返回 0。
func (b *Binance) At(t float64) float64 {
	b.mu.RLock(); defer b.mu.RUnlock()
	if len(b.hist) == 0 || t < b.hist[0].t { return 0 }
	i := sort.Search(len(b.hist), func(i int) bool { return b.hist[i].t > t }) - 1
	if i < 0 { return 0 }
	return b.hist[i].p
}

// Sigma：过去 windowS 秒的 1s 对数收益标准差（前向填充；样本数 < minN 返回 0）。
func (b *Binance) Sigma(nowMs float64, windowS int64, minN int) float64 {
	b.mu.Lock(); defer b.mu.Unlock()
	now := int64(nowMs / 1000)
	for s := range b.sec { if s < now-windowS-10 { delete(b.sec, s) } }
	var last, ss float64; n := 0
	for s := now - windowS; s < now; s++ {
		p, ok := b.sec[s]
		if !ok { p = last }
		if p > 0 && last > 0 { r := math.Log(p / last); ss += r * r; n++ }
		if p > 0 { last = p }
	}
	if n < minN || ss == 0 { return 0 }
	return math.Sqrt(ss / float64(n))
}

// ---------------- predict 盘口 ----------------

type Book struct {
	Asks, Bids [][2]float64 // Up 价格计价
	U, T       float64      // 服务器 updateTimestampMs、本机收到时间
}

type Predict struct {
	Key     string
	mu      sync.RWMutex
	books   map[string]*Book
	want    map[string]bool
	Updates chan string
}

func NewPredict(key string) *Predict {
	return &Predict{Key: key, books: map[string]*Book{}, want: map[string]bool{}, Updates: make(chan string, 64)}
}

func (p *Predict) Get(mid string) *Book { p.mu.RLock(); defer p.mu.RUnlock(); return p.books[mid] }

// SetMarkets：设置要订阅的市场（当前窗口 + 下一个窗口）。
func (p *Predict) SetMarkets(mids ...string) {
	p.mu.Lock(); defer p.mu.Unlock()
	p.want = map[string]bool{}
	for _, m := range mids { p.want[m] = true }
}

func (p *Predict) Run() {
	for {
		h := http.Header{}; h.Set("x-api-key", p.Key)
		c, _, err := websocket.DefaultDialer.Dial("wss://ws.predict.fun/ws", h)
		if err != nil { time.Sleep(2 * time.Second); continue }
		var wmu sync.Mutex
		subs := map[string]bool{}; req := 0
		done := make(chan struct{})
		go func() { // 订阅管理
			t := time.NewTicker(500 * time.Millisecond); defer t.Stop()
			for { select {
			case <-done: return
			case <-t.C:
				p.mu.RLock(); want := map[string]bool{}; for k := range p.want { want[k] = true }; p.mu.RUnlock()
				wmu.Lock()
				for m := range subs { if !want[m] { req++; _ = c.WriteJSON(map[string]any{"method": "unsubscribe", "requestId": req, "params": []string{"predictOrderbook/" + m}}); delete(subs, m) } }
				for m := range want { if !subs[m] { req++; _ = c.WriteJSON(map[string]any{"method": "subscribe", "requestId": req, "params": []string{"predictOrderbook/" + m}}); subs[m] = true } }
				wmu.Unlock()
			} }
		}()
		for {
			_, msg, err := c.ReadMessage()
			if err != nil { break }
			t := NowMs()
			var d struct{ Type, Topic string; Data json.RawMessage }
			if json.Unmarshal(msg, &d) != nil || d.Type != "M" { continue }
			if d.Topic == "heartbeat" {
				var ts any; _ = json.Unmarshal(d.Data, &ts)
				wmu.Lock(); _ = c.WriteJSON(map[string]any{"method": "heartbeat", "data": ts}); wmu.Unlock(); continue
			}
			if len(d.Topic) > 17 && d.Topic[:17] == "predictOrderbook/" {
				var x struct{ Asks, Bids [][2]float64; UpdateTimestampMs float64 }
				if json.Unmarshal(d.Data, &x) != nil { continue }
				mid := d.Topic[17:]
				p.mu.Lock(); p.books[mid] = &Book{Asks: x.Asks, Bids: x.Bids, U: x.UpdateTimestampMs, T: t}; p.mu.Unlock()
				select { case p.Updates <- mid: default: }
			}
		}
		close(done); c.Close(); time.Sleep(2 * time.Second)
	}
}

// ---------------- 轻量录制（只录 bookTicker） ----------------

// HourlyRec：按 UTC 小时写 <dir>/<YYYYMMDD_HH>_<name>.csv.gz；跨小时关闭旧文件（gzip 收尾）。写失败只丢数据，不影响交易。
type HourlyRec struct {
	Dir, Name string
	mu        sync.Mutex
	hr        string
	f         *os.File
	z         *gzip.Writer
}

func (r *HourlyRec) Line(tMs float64, format string, a ...any) {
	hr := time.UnixMilli(int64(tMs)).UTC().Format("20060102_15")
	r.mu.Lock(); defer r.mu.Unlock()
	if hr != r.hr {
		r.closeLocked()
		f, err := os.OpenFile(filepath.Join(r.Dir, hr+"_"+r.Name+".csv.gz"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil { return }
		r.f, r.z, r.hr = f, gzip.NewWriter(f), hr
	}
	if r.z != nil { fmt.Fprintf(r.z, format, a...) }
}

func (r *HourlyRec) closeLocked() {
	if r.z != nil { _ = r.z.Close() }
	if r.f != nil { _ = r.f.Close() }
	r.z, r.f, r.hr = nil, nil, ""
}

// Flush：定时调用（main 每 5 秒），进程被杀也最多丢几秒数据。
func (r *HourlyRec) Flush() {
	if r == nil { return }
	r.mu.Lock(); defer r.mu.Unlock()
	if r.z != nil { _ = r.z.Flush() }
}

// Close：进程退出时调用，保证最后一个小时的 gzip 完整。
func (r *HourlyRec) Close() { r.mu.Lock(); defer r.mu.Unlock(); r.closeLocked() }
