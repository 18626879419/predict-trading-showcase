package main

import (
	"testing"

	"pfexec/predict"
)

// 测试用假私钥（全 1，非真实密钥）；只构造签名、不联网。
const testPK = "1111111111111111111111111111111111111111111111111111111111111111"

func testServer(t *testing.T) *server {
	c, err := predict.NewClient("test-key", testPK)
	if err != nil {
		t.Fatal(err)
	}
	return &server{c: c}
}

func data(t *testing.T, out map[string]any) map[string]any {
	if out["ok"] != true {
		t.Fatalf("应成功：%v", out)
	}
	return out["body"].(map[string]any)["data"].(map[string]any)
}

var base = req{Op: "build", Token: "123456789", Price2: 57, Qty2: 351, FeeBps: 200, TTL: 125, Salt: "42", Exp: 1792000000}

func TestFOKDefaultFalse(t *testing.T) {
	d := data(t, testServer(t).handle(base))
	if d["isFillOrKill"] != false || d["isPostOnly"] != false || d["strategy"] != "LIMIT" {
		t.Fatalf("缺省应与旧行为一致：%v", d)
	}
}

func TestFOKTrue(t *testing.T) {
	r := base
	r.FOK = true
	d := data(t, testServer(t).handle(r))
	if d["isFillOrKill"] != true || d["isPostOnly"] != false || d["strategy"] != "MARKET" || d["isMinAmountOut"] != true {
		t.Fatalf("fill_or_kill=true 应为 MARKET + isFillOrKill + isMinAmountOut：%v", d)
	}
	o := d["order"].(map[string]any)
	if o["makerAmount"] != "2000700000000000000" || o["takerAmount"] != "3510000000000000000" {
		t.Fatalf("签名金额应锁定均价 0.57（maker=0.57×3.51, taker=3.51）：%v %v", o["makerAmount"], o["takerAmount"])
	}
}

func TestFOKDoesNotChangeSignature(t *testing.T) {
	s := testServer(t)
	a := base
	b := base
	b.FOK = true
	ha := s.handle(a)["hash"]
	hb := s.handle(b)["hash"]
	if ha != hb {
		t.Fatalf("isFillOrKill 不在签名范围内，hash 应相同：%v vs %v", ha, hb)
	}
}

func TestFOKWithPostOnlyRejected(t *testing.T) {
	r := base
	r.FOK = true
	r.PostOnly = true
	out := testServer(t).handle(r)
	if out["ok"] != false || out["unsupported"] == true {
		t.Fatalf("互斥组合应拒绝且不能标 unsupported（否则 Python 会自己重发）：%v", out)
	}
}

func TestMarketNoFOK(t *testing.T) {
	r := base
	r.Market = true
	d := data(t, testServer(t).handle(r))
	if d["strategy"] != "MARKET" || d["isFillOrKill"] != false {
		t.Fatalf("market=true 应为 MARKET 且不 FOK：%v", d)
	}
}

func TestMinAmountOut(t *testing.T) {
	r := base
	r.FOK = true
	r.MinOut = true
	d := data(t, testServer(t).handle(r))
	if d["isMinAmountOut"] != true || d["strategy"] != "MARKET" {
		t.Fatalf("min_amount_out=true 应写入：%v", d)
	}
}
