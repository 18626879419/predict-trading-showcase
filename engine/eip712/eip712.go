// Package eip712 实现 predict.fun CTF Exchange 订单的 EIP-712 哈希与签名。
// 与 predict-sdk（Python）的 build_typed_data_hash / sign_typed_data_order 逐字节一致（见 eip712_test.go 对拍）。
package eip712

import (
	"encoding/hex"
	"errors"
	"math/big"
	"strings"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"
)

const (
	ProtocolName    = "predict.fun CTF Exchange"
	ProtocolVersion = "1"
	ChainIDBNB      = 56
	CTFExchange     = "0x8BC070BEdAB741406F4B1Eb65A72bee27894B689"
)

// Order 与 predict-sdk 的 Order 字段一一对应。
type Order struct {
	Salt          *big.Int
	Maker         [20]byte
	Signer        [20]byte
	Taker         [20]byte
	TokenID       *big.Int
	MakerAmount   *big.Int
	TakerAmount   *big.Int
	Expiration    *big.Int
	Nonce         *big.Int
	FeeRateBps    *big.Int
	Side          uint8
	SignatureType uint8
}

func keccak(parts ...[]byte) [32]byte {
	h := sha3.NewLegacyKeccak256()
	for _, p := range parts {
		h.Write(p)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

var (
	domainTypeHash = keccak([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))
	orderTypeHash  = keccak([]byte("Order(uint256 salt,address maker,address signer,address taker,uint256 tokenId,uint256 makerAmount," +
		"uint256 takerAmount,uint256 expiration,uint256 nonce,uint256 feeRateBps,uint8 side,uint8 signatureType)"))
)

func word(x *big.Int) []byte { // uint256 → 32 字节大端
	b := make([]byte, 32)
	x.FillBytes(b)
	return b
}
func wordAddr(a [20]byte) []byte { b := make([]byte, 32); copy(b[12:], a[:]); return b }
func wordU8(v uint8) []byte    { b := make([]byte, 32); b[31] = v; return b }

// DomainSeparator 计算域分隔符（启动时算一次即可）。
func DomainSeparator(chainID int64, verifyingContract [20]byte) [32]byte {
	n := keccak([]byte(ProtocolName))
	v := keccak([]byte(ProtocolVersion))
	return keccak(domainTypeHash[:], n[:], v[:], word(big.NewInt(chainID)), wordAddr(verifyingContract))
}

// StructHash 计算订单结构哈希。
func StructHash(o *Order) [32]byte {
	return keccak(orderTypeHash[:], word(o.Salt), wordAddr(o.Maker), wordAddr(o.Signer), wordAddr(o.Taker), word(o.TokenID),
		word(o.MakerAmount), word(o.TakerAmount), word(o.Expiration), word(o.Nonce), word(o.FeeRateBps), wordU8(o.Side), wordU8(o.SignatureType))
}

// Digest = keccak256(0x1901 ‖ domainSeparator ‖ structHash)，即提交给平台的订单 hash。
func Digest(domain [32]byte, o *Order) [32]byte {
	s := StructHash(o)
	return keccak([]byte{0x19, 0x01}, domain[:], s[:])
}

// Sign 对 digest 做 secp256k1 签名，返回 65 字节 r‖s‖v（v=27/28），与 eth_account 相同（RFC6979 确定性、low-s）。
func Sign(priv *secp256k1.PrivateKey, digest [32]byte) [65]byte {
	compact := ecdsa.SignCompact(priv, digest[:], false) // [27+recid] ‖ r ‖ s
	var out [65]byte
	copy(out[:64], compact[1:])
	out[64] = compact[0]
	return out
}

// ---------- 解析工具 ----------

func ParseAddr(s string) ([20]byte, error) {
	var a [20]byte
	b, err := hex.DecodeString(strings.TrimPrefix(strings.ToLower(s), "0x"))
	if err != nil || len(b) != 20 {
		return a, errors.New("bad address: " + s)
	}
	copy(a[:], b)
	return a, nil
}

func ParseInt(s string) (*big.Int, error) {
	x, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return nil, errors.New("bad int: " + s)
	}
	return x, nil
}

func ParsePriv(hexkey string) (*secp256k1.PrivateKey, error) {
	b, err := hex.DecodeString(strings.TrimPrefix(hexkey, "0x"))
	if err != nil || len(b) != 32 {
		return nil, errors.New("bad private key")
	}
	return secp256k1.PrivKeyFromBytes(b), nil
}
