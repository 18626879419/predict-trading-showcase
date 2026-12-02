package feed

import ("encoding/json"; "path/filepath"; "testing")

func TestBookTickerCase(t *testing.T) {
	var d struct{ B string `json:"b"`; BQ string `json:"B"`; A string `json:"a"`; AQ string `json:"A"` }
	_ = json.Unmarshal([]byte(`{"u":1,"s":"BTCUSDT","b":"60000.1","B":"0.5","a":"60000.2","A":"1.2"}`), &d)
	if d.B != "60000.1" || d.A != "60000.2" { t.Fatal(d) }
}

func TestAggTradeCase(t *testing.T) {
	var d struct{ Q string `json:"q"`; M bool `json:"m"`; Ign bool `json:"M"` }
	_ = json.Unmarshal([]byte(`{"e":"aggTrade","q":"0.5","m":false,"M":true}`), &d)
	if d.M { t.Fatal("m 被大写 M 覆盖了") }
}

// 2026-10-24：永续 bookTicker 同时有 "e"(字符串) 与 "E"(整数)，必须各自声明，否则整条解析失败。
func TestPerpBookTickerCase(t *testing.T) {
	var d bookTicker
	err := json.Unmarshal([]byte(`{"e":"bookTicker","u":1,"s":"BTCUSDT","b":"80000.1","B":"3.2","a":"80000.2","A":"1.1","T":1792826000123,"E":1792826000125}`), &d)
	if err != nil || d.B != "80000.1" || d.A != "80000.2" || d.E != 1792826000125 || d.Ev != "bookTicker" { t.Fatal(err, d) }
}

func TestHourlyRec(t *testing.T) {
	d := t.TempDir(); r := &HourlyRec{Dir: d, Name: "perp"}
	r.Line(1792826000123, "%d\n", 1); r.Line(1792826000124, "%d\n", 2); r.Close()
	if m, _ := filepath.Glob(filepath.Join(d, "*_perp.csv.gz")); len(m) != 1 { t.Fatal(m) }
}
