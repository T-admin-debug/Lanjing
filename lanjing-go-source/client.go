package main

import (
	"bytes"
	"crypto/aes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const REST_URL = "https://lanjing.venustech.com.cn:8443"
const VERSION = "3.5.2"

// 服务端 1024 位公钥 (Config.a)
const SERVER_PUBKEY_B64 = "MIGfMA0GCSqGSIb3DQEBAQUAA4GNADCBiQKBgQCKCG6gl96BySDkoey2FyBJztbUOBHSC2vRUIDFCKKHlBpTqz5PsVowsnxfhnbl4591o1mQD6TBfnCmxMIv6dDcdxxpKoGH1WCxn0B9M+ue1cuKevqRN3gvMEf/DQMnrznT6dp1zNDmeBAqWZpDLTp/sAHoddiUes5+hOifK4JhGwIDAQAB"

var httpClient = &http.Client{
	Timeout: 25 * time.Second,
	Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // App 忽略证书校验
		DialContext:     dialWithDNSFallback,                   // DNS失败用缓存IP兜底
	},
}

const alphaNum = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func randKey(n int) string {
	b := make([]byte, n)
	max := big.NewInt(int64(len(alphaNum)))
	for i := range b {
		v, err := rand.Int(rand.Reader, max)
		if err != nil {
			// 极端情况回退到时间字符
			b[i] = alphaNum[time.Now().UnixNano()%int64(len(alphaNum))]
		} else {
			b[i] = alphaNum[v.Int64()]
		}
	}
	return string(b)
}

func parseServerPub() (*big.Int, *big.Int, error) {
	der, err := base64.StdEncoding.DecodeString(SERVER_PUBKEY_B64)
	if err != nil {
		return nil, nil, err
	}
	pub, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, nil, err
	}
	rsaPub, ok := pub.(*rsa.PublicKey)
	if !ok {
		return nil, nil, errors.New("not RSA public key")
	}
	return rsaPub.N, big.NewInt(int64(rsaPub.E)), nil
}

func aesEncrypt(plain []byte, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	// PKCS7
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	padded := make([]byte, len(plain)+pad)
	copy(padded, plain)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(pad)
	}
	out := make([]byte, len(padded))
	for i := 0; i < len(padded); i += aes.BlockSize {
		block.Encrypt(out[i:i+aes.BlockSize], padded[i:i+aes.BlockSize])
	}
	return out, nil
}

func aesDecrypt(ct []byte, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(ct)%aes.BlockSize != 0 {
		return nil, errors.New("bad ct len")
	}
	out := make([]byte, len(ct))
	for i := 0; i < len(ct); i += aes.BlockSize {
		block.Decrypt(out[i:i+aes.BlockSize], ct[i:i+aes.BlockSize])
	}
	if len(out) == 0 {
		return nil, errors.New("empty")
	}
	pad := int(out[len(out)-1])
	if pad < 1 || pad > aes.BlockSize || pad > len(out) {
		return nil, errors.New("bad padding")
	}
	return out[:len(out)-pad], nil
}

// SMBResponse 统一响应
type SMBResponse struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data"`
	Payload interface{} `json:"-"`
}

// smbRequest 复刻 App 的 smbRequest 加密协议
func smbRequest(path, method string, data map[string]interface{}, extra map[string]string, token string) (*SMBResponse, error) {
	if data == nil {
		data = map[string]interface{}{}
	}
	// 查询串
	q := []string{"v=" + VERSION}
	for k, v := range extra {
		q = append(q, k+"="+v)
	}
	url := REST_URL + path + "?" + strings.Join(q, "&")

	// 客户端 512 位 RSA 密钥对
	clientKey, err := GenerateKey512()
	if err != nil {
		return nil, err
	}
	pubB64 := clientKey.SPKIB64() // SPKI 格式（PKCS#1 格式实测服务端不兼容，会 9999）

	// 随机 AES key
	aesKey := randKey(16)

	// 业务 JSON
	bizJSON, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	encData, err := aesEncrypt(bizJSON, []byte(aesKey))
	if err != nil {
		return nil, err
	}
	dataB64 := base64.StdEncoding.EncodeToString(encData)

	// a = RSA(key + "@@@@" + 毫秒时间戳, 服务端公钥)
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	plain := aesKey + "@@@@" + ts
	n, e, err := parseServerPub()
	if err != nil {
		return nil, err
	}
	encA, err := RSAEncryptPKCS1v15(n, e, []byte(plain))
	if err != nil {
		return nil, err
	}
	aB64 := base64.StdEncoding.EncodeToString(encA)

	bodyMap := map[string]string{"data": dataB64, "a": aB64}
	bodyBytes, _ := json.Marshal(bodyMap)

	req, err := http.NewRequest(strings.ToUpper(method), url, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("user-agent", "uni-app (Immersed/24.0)") // 模拟 App UA
	req.Header.Set("b", pubB64)
	if token != "" {
		req.Header.Set("bwToken", token)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var outer struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		A       string `json:"a"`
		Data    string `json:"data"`
	}
	if err := json.Unmarshal(raw, &outer); err != nil {
		return nil, errors.New("non-json: " + string(raw[:min(len(raw), 200)]))
	}

	ret := &SMBResponse{Code: outer.Code, Message: outer.Message}

	// 解密响应
	if outer.A != "" {
		aBytes, err := base64.StdEncoding.DecodeString(outer.A)
		if err == nil {
			respKey, err := clientKey.DecryptPKCS1v15(aBytes)
			if err == nil && outer.Data != "" {
				ct, err := base64.StdEncoding.DecodeString(outer.Data)
				if err == nil {
					dec, err := aesDecrypt(ct, respKey)
					if err == nil {
						var payload interface{}
						if json.Unmarshal(dec, &payload) == nil {
							ret.Payload = payload
						} else {
							// data 可能是纯字符串 (如 sendLoginCode 返回脱敏手机号)
							ret.Payload = string(dec)
						}
					}
				}
			}
		}
	}
	return ret, nil
}
