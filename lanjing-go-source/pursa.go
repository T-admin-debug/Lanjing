package main

// 纯 Go 512-bit RSA (JSEncrypt 兼容)：密钥生成 / SPKI-DER / PKCS#1 v1.5
// Go 1.24+ 的 crypto/rsa 拒绝 <1024 位, 故用 math/big 自行实现。

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"math/big"
)

type RSAKey struct {
	N *big.Int
	E *big.Int
	D *big.Int
}

var smallPrimes = []int64{2, 3, 5, 7, 11, 13, 17, 19, 23, 29, 31, 37}

func isProbablePrime(n *big.Int, k int) bool {
	if n.Cmp(big.NewInt(2)) < 0 {
		return false
	}
	for _, p := range smallPrimes {
		bp := big.NewInt(p)
		if n.Cmp(bp) == 0 {
			return true
		}
		if new(big.Int).Mod(n, bp).Sign() == 0 {
			return false
		}
	}
	// Miller-Rabin
	n1 := new(big.Int).Sub(n, big.NewInt(1))
	d := new(big.Int).Set(n1)
	s := 0
	for new(big.Int).Mod(d, big.NewInt(2)).Sign() == 0 {
		d.Div(d, big.NewInt(2))
		s++
	}
	one := big.NewInt(1)
	n_1 := new(big.Int).Sub(n, one)
	for i := 0; i < k; i++ {
		a, err := rand.Int(rand.Reader, new(big.Int).Sub(n, big.NewInt(2)))
		if err != nil {
			return false
		}
		a.Add(a, big.NewInt(2))
		x := new(big.Int).Exp(a, d, n)
		if x.Cmp(one) == 0 || x.Cmp(n_1) == 0 {
			continue
		}
		composite := true
		for j := 1; j < s; j++ {
			x.Mul(x, x)
			x.Mod(x, n)
			if x.Cmp(n_1) == 0 {
				composite = false
				break
			}
		}
		if composite {
			return false
		}
	}
	return true
}

func genPrime(bits int) *big.Int {
	half := big.NewInt(1)
	half.Lsh(half, uint(bits-1))
	for {
		c, err := rand.Int(rand.Reader, half)
		if err != nil {
			continue
		}
		c.Add(c, half)              // 保证最高位为 1
		c.Add(c, big.NewInt(1))     // 保证为奇数
		if isProbablePrime(c, 24) {
			return c
		}
	}
}

func GenerateKey512() (*RSAKey, error) {
	e := big.NewInt(65537)
	for {
		p := genPrime(256)
		q := genPrime(256)
		if p.Cmp(q) == 0 {
			continue
		}
		n := new(big.Int).Mul(p, q)
		if n.BitLen() != 512 {
			continue
		}
		p1 := new(big.Int).Sub(p, big.NewInt(1))
		q1 := new(big.Int).Sub(q, big.NewInt(1))
		phi := new(big.Int).Mul(p1, q1)
		if new(big.Int).GCD(nil, nil, e, phi).Cmp(big.NewInt(1)) != 0 {
			continue
		}
		d := new(big.Int).ModInverse(e, phi)
		if d == nil {
			continue
		}
		return &RSAKey{N: n, E: e, D: d}, nil
	}
}

// DER 编码辅助
func derLen(n int) []byte {
	if n < 0x80 {
		return []byte{byte(n)}
	}
	b := make([]byte, 0)
	t := n
	for t > 0 {
		b = append([]byte{byte(t & 0xff)}, b...)
		t >>= 8
	}
	return append([]byte{byte(0x80 | len(b))}, b...)
}

func derInt(v *big.Int) []byte {
	b := v.Bytes()
	if len(b) == 0 {
		b = []byte{0}
	}
	if b[0]&0x80 != 0 {
		b = append([]byte{0}, b...)
	}
	out := []byte{0x02}
	out = append(out, derLen(len(b))...)
	out = append(out, b...)
	return out
}

func derSeq(items ...[]byte) []byte {
	body := make([]byte, 0)
	for _, it := range items {
		body = append(body, it...)
	}
	out := []byte{0x30}
	out = append(out, derLen(len(body))...)
	out = append(out, body...)
	return out
}

// SPKI DER base64：和 pure_rsa.spki_der_b64 完全一致
func (k *RSAKey) SPKIB64() string {
	rsaPub := derSeq(derInt(k.N), derInt(k.E))
	alg := derSeq(
		[]byte{0x06, 0x09, 0x2a, 0x86, 0x48, 0x86, 0xf7, 0x0d, 0x01, 0x01, 0x01},
		[]byte{0x05, 0x00},
	)
	bitstr := []byte{0x03}
	bitstr = append(bitstr, derLen(len(rsaPub)+1)...)
	bitstr = append(bitstr, 0x00)
	bitstr = append(bitstr, rsaPub...)
	spki := derSeq(alg, bitstr)
	return base64.StdEncoding.EncodeToString(spki)
}

// PKCS#1 v1.5 加密（用公钥 n,e）—— 加密服务端传来的 key
func RSAEncryptPKCS1v15(n, e *big.Int, msg []byte) ([]byte, error) {
	klen := (n.BitLen() + 7) / 8
	if len(msg) > klen-11 {
		return nil, errors.New("message too long")
	}
	psLen := klen - 3 - len(msg)
	ps := make([]byte, psLen)
	for i := range ps {
		// PS 为非零随机字节 (1..255)
		for {
			b, err := rand.Int(rand.Reader, big.NewInt(255))
			if err != nil {
				return nil, err
			}
			v := int(b.Int64()) + 1
			if v >= 1 && v <= 255 {
				ps[i] = byte(v)
				break
			}
		}
	}
	em := make([]byte, 0, klen)
	em = append(em, 0x00, 0x02)
	em = append(em, ps...)
	em = append(em, 0x00)
	em = append(em, msg...)
	m := new(big.Int).SetBytes(em)
	c := new(big.Int).Exp(m, e, n)
	return c.Bytes(), nil
}

// PKCS#1 v1.5 解密（用私钥 d）—— 解服务端返回的 AES key
func (k *RSAKey) DecryptPKCS1v15(ct []byte) ([]byte, error) {
	klen := (k.N.BitLen() + 7) / 8
	c := new(big.Int).SetBytes(ct)
	m := new(big.Int).Exp(c, k.D, k.N)
	b := m.Bytes()
	// 左补零到 klen
	if len(b) < klen {
		pad := make([]byte, klen-len(b))
		b = append(pad, b...)
	}
	if len(b) < 2 || b[0] != 0x00 || b[1] != 0x02 {
		return nil, errors.New("bad padding head")
	}
	sep := -1
	for i := 2; i < len(b); i++ {
		if b[i] == 0x00 {
			sep = i
			break
		}
	}
	if sep < 0 {
		return nil, errors.New("bad padding")
	}
	return b[sep+1:], nil
}
