// probe：安全测速（不会成交）。在"下一个尚未开始的窗口"挂 Up 0.01×100 份的 post-only 买单并立即撤销，
// 用账户事件 websocket 的 orderAccepted 服务器时间戳，测"开始提交 → 平台接受"的延迟。
// 环境变量：PREDICT_API_KEY、PF_PK（由包装脚本从 SSM 读取，不落盘、不打印）。
package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"pfexec/predict"
)

func nowMs() float64 { return float64(time.Now().UnixNano()) / 1e6 }

func main() {
	c, err := predict.NewClient(os.Getenv("PREDICT_API_KEY"), os.Getenv("PF_PK"))
	if err != nil {
		panic(err)
	}
	if err := c.Auth(); err != nil {
		panic(err)
	}
	fmt.Println("钱包", c.AddrHex, "JWT OK")
	accepted := map[string]float64{}
	var mu sync.Mutex
	h := http.Header{}
	h.Set("x-api-key", c.Key)
	ws, _, err := websocket.DefaultDialer.Dial("wss://ws.predict.fun/ws", h)
	if err != nil {
		panic(err)
	}
	_ = ws.WriteJSON(map[string]any{"method": "subscribe", "requestId": 1, "params": []string{"predictWalletEvents/" + c.JWT}})
	go func() {
		for {
			_, msg, err := ws.ReadMessage()
			if err != nil {
				return
			}
			var d map[string]any
			_ = json.Unmarshal(msg, &d)
			if d["topic"] == "heartbeat" {
				mu.Lock(); _ = ws.WriteJSON(map[string]any{"method": "heartbeat", "data": d["data"]}); mu.Unlock()
				continue
			}
			if x, ok := d["data"].(map[string]any); ok && x["type"] == "orderAccepted" {
				mu.Lock(); accepted[x["orderHash"].(string)] = x["timestamp"].(float64); mu.Unlock()
			}
		}
	}()
	ws0 := time.Now().Unix()/300*300 + 300
	mk, err := c.MarketBySlug(fmt.Sprintf("btc-updown-5m-%d", ws0))
	if err != nil {
		panic(err)
	}
	fmt.Println("测试市场", mk.ID, "（下一个窗口，尚未开始）")
	stop := make(chan struct{})
	go c.KeepAlive(10*time.Second, stop)
	time.Sleep(time.Second)
	type res struct{ mode string; sendToAcc, sendToResp, sign float64 }
	var R []res
	for _, mode := range []string{"现场签名", "预签名"} {
		for i := 0; i < 10; i++ {
			var o *predict.SignedOrder
			if mode == "预签名" {
				o, _ = c.BuildBuy(mk.Tokens[1], 1, 10000, mk.FeeBps, 130*time.Second, true)
			}
			t0 := nowMs()
			sign := 0.0
			if mode == "现场签名" {
				o, err = c.BuildBuy(mk.Tokens[1], 1, 10000, mk.FeeBps, 130*time.Second, true)
				if err != nil { panic(err) }
				sign = nowMs() - t0
			}
			r, err := c.Post(o)
			t1 := nowMs()
			if err != nil {
				fmt.Println("下单失败:", err); continue
			}
			id := fmt.Sprint(r["data"].(map[string]any)["orderId"])
			time.Sleep(400 * time.Millisecond)
			if _, err := c.Cancel(id); err != nil { fmt.Println("撤单失败:", err) }
			mu.Lock(); acc, ok := accepted[o.Hash]; mu.Unlock()
			if !ok { time.Sleep(600 * time.Millisecond); mu.Lock(); acc, ok = accepted[o.Hash]; mu.Unlock() }
			if ok {
				R = append(R, res{mode, acc - t0, t1 - t0, sign})
			}
			fmt.Printf("REC %s %s %.3f %.3f %.3f %.3f\n", mode, o.Hash, t0, t0+sign, t1, acc)
			time.Sleep(700 * time.Millisecond)
		}
	}
	close(stop)
	for _, mode := range []string{"现场签名", "预签名"} {
		var a, b, s []float64
		for _, r := range R {
			if r.mode == mode { a = append(a, r.sendToAcc); b = append(b, r.sendToResp); s = append(s, r.sign) }
		}
		q := func(x []float64) string {
			if len(x) == 0 { return "-" }
			sort.Float64s(x)
			return fmt.Sprintf("%.1f / %.1f / %.1f", x[len(x)/10], x[len(x)/2], x[len(x)*9/10])
		}
		fmt.Printf("[Go·%s] 样本 %d  开始→平台接受 ms(10/50/90%%): %s  开始→收到响应: %s  签名: %s\n", mode, len(a), q(a), q(b), q(s))
	}
}
