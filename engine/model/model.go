// Package model：手续费与下单规划（逐档吃单、额度裁剪、最小下单额）。合理价 fair 由调用方提供，公开版不含定价模型。
package model

import "math"

// FeeFrac：吃单买入价 p 时被扣掉的份额比例（链上验证：fee_rate·min(p,1−p)/p）。
func FeeFrac(p, feeRate float64) float64 {
	if p <= 0 || p >= 1 { return 1 }
	return feeRate * math.Min(p, 1-p) / p
}

type Level struct{ P, Q float64 }

// PlanBuy：在升序卖盘上只吃 净优势 > minEdge 且 ≤ maxPrice 的价位；返回限价（0.01 单位整数）与份额（0.01 单位整数）。
func PlanBuy(levels []Level, fair, minEdge, feeRate, maxUSD, maxPrice, minUSD float64) (price2, qty2 int64, ok bool) {
	limit, qty := 0.0, 0.0
	for _, lv := range levels {
		if lv.P > maxPrice+1e-9 || lv.Q <= 0 { break }
		if (1-FeeFrac(lv.P, feeRate))*fair-lv.P <= minEdge { break }
		limit = lv.P; qty += lv.Q
	}
	if limit == 0 { return 0, 0, false }
	if c := math.Floor(maxUSD/limit*100) / 100; qty > c { qty = c }
	qty = math.Floor(qty*100) / 100
	price2 = int64(math.Round(limit * 100)); qty2 = int64(math.Round(qty * 100))
	if qty2 < 1 || float64(price2)*float64(qty2)/1e4 < minUSD { return 0, 0, false }
	return price2, qty2, true
}
