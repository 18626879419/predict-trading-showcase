package model

import ("math"; "testing")

func TestFee(t *testing.T) {
	if math.Abs(FeeFrac(0.23, 0.02)*10.16-0.2032) > 1e-3 { t.Fatal("fee") }
	if FeeFrac(0, 0.02) != 1 || FeeFrac(1, 0.02) != 1 { t.Fatal("bounds") }
}

// 示例参数，与任何线上配置无关
func TestPlanBuy(t *testing.T) {
	lv := []Level{{0.40, 10}, {0.45, 10}, {0.60, 100}}
	p, q, ok := PlanBuy(lv, 0.65, 0.1, 0.02, 100, 0.9, 1.0)
	if !ok || p != 45 || q != 2000 { t.Fatal(p, q, ok) }
	p, q, ok = PlanBuy(lv, 0.65, 0.1, 0.02, 2, 0.9, 1.0)
	if !ok || float64(p*q)/1e4 > 2+1e-9 { t.Fatal(p, q) }
	if _, _, ok = PlanBuy(lv, 0.50, 0.1, 0.02, 5, 0.9, 1.0); ok { t.Fatal("no edge") }
	if _, _, ok = PlanBuy([]Level{{0.95, 10}}, 0.99, 0.1, 0.02, 5, 0.9, 1.0); ok { t.Fatal("max price") }
}
