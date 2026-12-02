package eip712

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

type vec struct {
	Pk, Salt, Maker, Signer, Taker, TokenId, MakerAmount, TakerAmount, Expiration, Nonce, FeeRateBps string
	Side, SignatureType                                                                          uint8
	Hash, Signature, VerifyingContract                                                           string
	ChainId                                                                                      int64
}


// 与 predict-sdk 生成的 1000 组向量逐字节对拍：订单 hash 与签名必须完全一致。
func TestAgainstPythonSDK(t *testing.T) {
	path := os.Getenv("PF_VECTORS")
	if path == "" {
		path = "testdata/vectors.json"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Skip("no vectors: ", err)
	}
	var vs []vec
	if err := json.Unmarshal(raw, &vs); err != nil {
		t.Fatal(err)
	}
	for i, v := range vs {
		vc, _ := ParseAddr(v.VerifyingContract)
		dom := DomainSeparator(v.ChainId, vc)
		o := &Order{Side: v.Side, SignatureType: v.SignatureType}
		var e error
		if o.Salt, e = ParseInt(v.Salt); e != nil { t.Fatal(e) }
		if o.Maker, e = ParseAddr(v.Maker); e != nil { t.Fatal(e) }
		if o.Signer, e = ParseAddr(v.Signer); e != nil { t.Fatal(e) }
		if o.Taker, e = ParseAddr(v.Taker); e != nil { t.Fatal(e) }
		if o.TokenID, e = ParseInt(v.TokenId); e != nil { t.Fatal(e) }
		if o.MakerAmount, e = ParseInt(v.MakerAmount); e != nil { t.Fatal(e) }
		if o.TakerAmount, e = ParseInt(v.TakerAmount); e != nil { t.Fatal(e) }
		if o.Expiration, e = ParseInt(v.Expiration); e != nil { t.Fatal(e) }
		if o.Nonce, e = ParseInt(v.Nonce); e != nil { t.Fatal(e) }
		if o.FeeRateBps, e = ParseInt(v.FeeRateBps); e != nil { t.Fatal(e) }
		d := Digest(dom, o)
		if got := "0x" + hex.EncodeToString(d[:]); got != v.Hash {
			t.Fatalf("向量 %d hash 不一致: got %s want %s", i, got, v.Hash)
		}
		pk, err := ParsePriv(v.Pk)
		if err != nil { t.Fatal(err) }
		sig := Sign(pk, d)
		if got := "0x" + hex.EncodeToString(sig[:]); got != v.Signature {
			t.Fatalf("向量 %d 签名不一致: got %s want %s", i, got, v.Signature)
		}
	}
	t.Logf("%d 组向量的 hash 与签名全部一致", len(vs))
}


func BenchmarkDigestAndSign(b *testing.B) {
	pk, _ := ParsePriv("0x4c0883a69102937d6231471b5dbb6204fe5129617082792ae468d01a3f362318")
	vc, _ := ParseAddr(CTFExchange)
	dom := DomainSeparator(ChainIDBNB, vc)
	o := &Order{}
	o.Salt, _ = ParseInt("123456789"); o.TokenID, _ = ParseInt("123456789012345678901234567890")  // 合成数据
	o.MakerAmount, _ = ParseInt("1000000000000000000"); o.TakerAmount, _ = ParseInt("2000000000000000000")
	o.Expiration, _ = ParseInt("2000000000"); o.Nonce, _ = ParseInt("0"); o.FeeRateBps, _ = ParseInt("200")
	for i := 0; i < b.N; i++ {
		d := Digest(dom, o)
		_ = Sign(pk, d)
	}
}
