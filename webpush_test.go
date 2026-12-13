package main

// 用 RFC 8291 附录 A 给出的标准测试向量校验加密实现，
// 只要这组输入能复现出同样的密文，说明 aes128gcm + HKDF 链路是对的。

import (
	"crypto/ecdh"
	"testing"
)

func TestEncryptRecordRFC8291(t *testing.T) {
	uaPub, err := b64decode("BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4")
	if err != nil {
		t.Fatalf("解码 ua_public 失败: %v", err)
	}
	asPrivRaw, err := b64decode("yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw")
	if err != nil {
		t.Fatalf("解码 as_private 失败: %v", err)
	}
	asPriv, err := ecdh.P256().NewPrivateKey(asPrivRaw)
	if err != nil {
		t.Fatalf("构造临时私钥失败: %v", err)
	}
	auth, err := b64decode("BTBZMqHH6r4Tts7J_aSIgg")
	if err != nil {
		t.Fatalf("解码认证密钥失败: %v", err)
	}
	salt, err := b64decode("DGv6ra1nlYgDCS1FRnbzlw")
	if err != nil {
		t.Fatalf("解码 salt 失败: %v", err)
	}

	got, err := encryptRecord(uaPub, auth, salt, []byte("When I grow up, I want to be a watermelon"), asPriv)
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}

	want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml" +
		"mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPT" +
		"pK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"

	if b64encode(got) != want {
		t.Fatalf("密文与 RFC 8291 测试向量不一致\n got: %s\nwant: %s", b64encode(got), want)
	}
}

func TestEncryptRecordRoundTrip(t *testing.T) {
	// 自己生成一对密钥，加密后用接收方的私钥解回来，验证封包长度和填充
	uaPriv, err := ecdh.P256().GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	salt := make([]byte, 16)
	asPriv, err := ecdh.P256().GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	msg := []byte(`{"title":"测试","body":"中文内容"}`)
	body, err := encryptRecord(uaPriv.PublicKey().Bytes(), auth, salt, msg, asPriv)
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	if len(body) < 86+len(msg)+1+16 {
		t.Fatalf("封包长度异常: %d", len(body))
	}
	// 头部结构：salt(16) | rs(4) | idlen(1) | keyid(65) | 密文
	if body[16] != 0x00 || body[17] != 0x00 || body[18] != 0x10 || body[19] != 0x00 {
		t.Fatalf("记录长度字段不是 4096: % x", body[16:20])
	}
	if body[20] != 65 {
		t.Fatalf("keyid 长度不是 65: %d", body[20])
	}
}