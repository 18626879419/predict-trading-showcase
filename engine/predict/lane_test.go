package predict

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// testPrivHex 是不带 0x 前缀的 64 个 '1'；测试同时覆盖带与不带 0x 前缀两种写法。
const testPrivHex = "1111111111111111111111111111111111111111111111111111111111111111"

func newTestClient(t *testing.T) *Client {
	t.Helper()
	c, err := NewClient("test-key", "0x"+testPrivHex)
	if err != nil {
		c, err = NewClient("test-key", testPrivHex)
	}
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}

// TestSetLanesOne：n<=1 时保持单连接行为，Lanes 为空，pick() 退回 c.HTTP。
func TestSetLanesOne(t *testing.T) {
	c := newTestClient(t)
	if len(c.Lanes) != 0 {
		t.Fatalf("新 Client 不该有 lane，实际 %d", len(c.Lanes))
	}
	c.SetLanes(1)
	if len(c.Lanes) != 0 {
		t.Fatalf("SetLanes(1) 应保持单连接，实际 lane 数 %d", len(c.Lanes))
	}
	if got := c.pick(); got != c.HTTP {
		t.Fatalf("pick() 应退回 c.HTTP，实际 %p != %p", got, c.HTTP)
	}
	c.SetLanes(0)
	if len(c.Lanes) != 0 {
		t.Fatalf("SetLanes(0) 应保持单连接，实际 lane 数 %d", len(c.Lanes))
	}
	if got := c.pick(); got != c.HTTP {
		t.Fatalf("SetLanes(0) 后 pick() 应退回 c.HTTP")
	}
}

// TestObserveMedianKeep：滑动窗口 keep 条 + 中位数（偶数条取中间两数平均）。
func TestObserveMedianKeep(t *testing.T) {
	l := &Lane{}
	if got := l.Median(); got != 0 {
		t.Fatalf("无数据时 Median 应为 0，实际 %v", got)
	}

	l.Observe(10, 3)
	l.Observe(20, 3)
	l.Observe(30, 3)
	if got := l.Median(); got != 20 {
		t.Fatalf("10,20,30 的中位数应为 20，实际 %v", got)
	}

	l.Observe(100, 3) // 窗口变成 20,30,100
	if got := l.Median(); got != 30 {
		t.Fatalf("20,30,100 的中位数应为 30，实际 %v", got)
	}

	e := &Lane{}
	for _, v := range []float64{10, 20, 30, 40} {
		e.Observe(v, 4)
	}
	if got := e.Median(); got != 25 {
		t.Fatalf("10,20,30,40 的中位数应为 25，实际 %v", got)
	}

	// keep<=0 表示不裁剪
	k := &Lane{}
	k.Observe(1, 0)
	k.Observe(3, 0)
	if got := k.Median(); got != 2 {
		t.Fatalf("不裁剪时 1,3 的中位数应为 2，实际 %v", got)
	}
}

// TestReselect：选中位数最小的线路；全部无数据时保持当前下标（0）。
func TestReselect(t *testing.T) {
	c := newTestClient(t)
	c.SetLanes(3)
	if len(c.Lanes) != 3 {
		t.Fatalf("SetLanes(3) 应建 3 条 lane，实际 %d", len(c.Lanes))
	}
	c.Lanes[0].Observe(150, 3)
	c.Lanes[1].Observe(15, 3)
	// lane2 无数据

	if got := c.Reselect(); got != 1 {
		t.Fatalf("Reselect 应选出 lane1，实际 %d", got)
	}
	if got := c.pick(); got != c.Lanes[1].HTTP {
		t.Fatalf("pick() 应返回 Lanes[1].HTTP")
	}

	c2 := newTestClient(t)
	c2.SetLanes(2)
	if got := c2.Reselect(); got != 0 {
		t.Fatalf("全部无数据时 Reselect 应返回 0，实际 %d", got)
	}
	if got := c2.pick(); got != c2.Lanes[0].HTTP {
		t.Fatalf("全部无数据时 pick() 应返回 Lanes[0].HTTP")
	}
}

// TestRedialClears：Redial 清空窗口、中位数归零并累加计数。
func TestRedialClears(t *testing.T) {
	c := newTestClient(t)
	c.SetLanes(2)
	l := c.Lanes[0]
	l.Observe(12, 3)
	l.Observe(40, 3)
	if l.Median() <= 0 {
		t.Fatalf("Observe 后 Median 应大于 0，实际 %v", l.Median())
	}

	l.Redial()
	if got := l.Median(); got != 0 {
		t.Fatalf("Redial 后 Median 应为 0，实际 %v", got)
	}
	if got := l.Redials.Load(); got != 1 {
		t.Fatalf("Redial 计数应为 1，实际 %d", got)
	}
	if len(l.rtt) != 0 {
		t.Fatalf("Redial 后 rtt 窗口应清空，实际 %v", l.rtt)
	}
}

// rewriteRT 把请求的 scheme/host 改写成测试服务器地址后交给 next（ts.Client().Transport 信任测试证书）。
type rewriteRT struct {
	target *url.URL
	next   http.RoundTripper
}

func (r *rewriteRT) RoundTrip(req *http.Request) (*http.Response, error) {
	u := *req.URL
	u.Scheme = r.target.Scheme
	u.Host = r.target.Host
	req2 := req.Clone(req.Context())
	req2.URL = &u
	req2.Host = ""
	next := r.next
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(req2)
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return u
}

// TestPingLane：Base 是常量，用改写 RoundTripper 把 PingLane 的请求指向 httptest 服务器。
func TestPingLane(t *testing.T) {
	c := newTestClient(t)
	c.SetLanes(2)

	okSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/auth/message" {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":{"message":"hello"}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer okSrv.Close()
	c.Lanes[0].HTTP.Transport = &rewriteRT{target: mustURL(t, okSrv.URL), next: okSrv.Client().Transport}

	ms, err := c.PingLane(0)
	if err != nil {
		t.Fatalf("PingLane(0) 不应报错，实际 %v", err)
	}
	if ms < 0 {
		t.Fatalf("PingLane 返回耗时不应为负，实际 %v", ms)
	}

	// 服务器改成 500：PingLane 应返回 error（同时仍返回耗时）。
	badSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	}))
	defer badSrv.Close()
	c.Lanes[0].HTTP.Transport = &rewriteRT{target: mustURL(t, badSrv.URL), next: badSrv.Client().Transport}

	if ms, err = c.PingLane(0); err == nil {
		t.Fatalf("HTTP 500 时 PingLane 应返回 error（ms=%v）", ms)
	}

	// 越界下标应报错。
	if _, err := c.PingLane(9); err == nil {
		t.Fatalf("PingLane(9) 应返回 error")
	}
	if _, err := c.PingLane(-1); err == nil {
		t.Fatalf("PingLane(-1) 应返回 error")
	}

	// 顺带确认 404 也算错误（路径不匹配分支）。
	nfSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer nfSrv.Close()
	c.Lanes[1].HTTP.Transport = &rewriteRT{target: mustURL(t, nfSrv.URL), next: nfSrv.Client().Transport}
	if _, err := c.PingLane(1); err == nil {
		t.Fatalf("HTTP 404 时 PingLane 应返回 error")
	}
	_ = strings.TrimSpace // 保留 strings 依赖，防止后续删改时 import 悬空
}
