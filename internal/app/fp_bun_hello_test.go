package app

import (
	"context"
	"encoding/hex"
	"net"
	"testing"
	"time"

	utls "github.com/refraction-networking/utls"
)

// bunReferenceClientHello 是 opencode CLI v2.7.0 bun 档 ClientHello（归一化后）
// （Servername=opencode.ai）发往 opencode.ai 的完整 ClientHello 原始字节。
// 见 docs/labs/2026-10-24-bun-fingerprint-alignment.md。
const bunReferenceClientHello = "1603010200010001fc030300000000000000000000000000000000000000000000000000000000000000002000000000000000000000000000000000000000000000000000000000000000000022130113021303c02bc02fc02cc030cca9cca8c009c013c00ac014009c009d002f00350100019100000010000e00000b6f70656e636f64652e616900170000ff01000100000a00080006001d00170018000b00020100002300000010000b000908687474702f312e31000500050100000000000d001800160403080404010503080505010806060108070603020100120000003300260024001d00200000000000000000000000000000000000000000000000000000000000000000002d00020101002b00050403040303001500e90000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000"

// captureClientHello 用 net.Pipe 把 bun 档 spec 生成的 ClientHello 抓下来。
func captureClientHello(t *testing.T, sni string) []byte {
	t.Helper()
	c1, c2 := net.Pipe()
	defer c2.Close()

	done := make(chan []byte, 1)
	go func() {
		buf := make([]byte, 4096)
		var got []byte
		for {
			c2.SetReadDeadline(time.Now().Add(2 * time.Second))
			n, err := c2.Read(buf)
			if n > 0 {
				got = append(got, buf[:n]...)
			}
			if err != nil || len(got) >= 5 {
				// 已拿到完整记录头，按长度截断
				if len(got) >= 5 {
					need := 5 + int(got[3])<<8 + int(got[4])
					if len(got) >= need {
						done <- got[:need]
						return
					}
					continue
				}
				done <- got
				return
			}
		}
	}()

	u := utls.UClient(c1, &utls.Config{ServerName: sni}, utls.HelloCustom)
	if err := u.ApplyPreset(bunClientHelloSpec(nil)); err != nil {
		t.Fatalf("ApplyPreset: %v", err)
	}
	if net.ParseIP(sni) != nil {
		if err := u.RemoveSNIExtension(); err != nil {
			t.Fatalf("RemoveSNIExtension: %v", err)
		}
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = u.HandshakeContext(ctx) // 对端不会回 ServerHello，必然失败，hello 已写出
	}()

	select {
	case b := <-done:
		return b
	case <-time.After(3 * time.Second):
		t.Fatal("timed out capturing ClientHello")
		return nil
	}
}

// normalizeClientHello 抹掉每次连接都会变的随机字段（random / session id /
// key_share 公钥），只保留结构指纹。
func normalizeClientHello(t *testing.T, b []byte) []byte {
	t.Helper()
	out := append([]byte(nil), b...)
	body := out[5:]
	if len(body) < 44 || body[0] != 0x01 {
		t.Fatalf("not a ClientHello")
	}
	body = body[4:] // 跳过 handshake type + 3 字节长度
	// random
	copy(body[2:34], make([]byte, 32))
	// session id
	sidLen := int(body[34])
	off := 35
	copy(body[off:off+sidLen], make([]byte, sidLen))
	off += sidLen
	// ciphers
	csLen := int(body[off])<<8 | int(body[off+1])
	off += 2 + csLen
	// compression
	compLen := int(body[off])
	off += 1 + compLen
	// extensions
	extLen := int(body[off])<<8 | int(body[off+1])
	off += 2
	end := off + extLen
	for off+4 <= end {
		et := int(body[off])<<8 | int(body[off+1])
		el := int(body[off+2])<<8 | int(body[off+3])
		val := body[off+4 : off+4+el]
		if et == 51 && len(val) >= 4 { // key_share: 抹掉每个条目的公钥
			inner := 2
			for inner+4 <= len(val) {
				l := int(val[inner+2])<<8 | int(val[inner+3])
				copy(val[inner+4:inner+4+l], make([]byte, l))
				inner += 4 + l
			}
		}
		off += 4 + el
	}
	return out
}

// TestBunClientHelloSpec_MatchesCapture 断言 bun 档生成的 ClientHello 与真实
// opencode CLI 抓包逐字节一致（随机字段归一化后）。
func TestBunClientHelloSpec_MatchesCapture(t *testing.T) {
	want, err := hex.DecodeString(bunReferenceClientHello)
	if err != nil {
		t.Fatal(err)
	}
	got := captureClientHello(t, "opencode.ai")

	gotN := normalizeClientHello(t, got)
	wantN := normalizeClientHello(t, want)

	if len(gotN) != len(wantN) {
		t.Fatalf("length mismatch: got %d want %d", len(gotN), len(wantN))
	}
	for i := range gotN {
		if gotN[i] != wantN[i] {
			t.Fatalf("differs at byte %d:\ngot  %s\nwant %s", i,
				hex.EncodeToString(gotN[i:min(i+16, len(gotN))]),
				hex.EncodeToString(wantN[i:min(i+16, len(wantN))]))
		}
	}
}

// TestBunClientHelloSpec_SNI 域名连接时 server_name 出现在首位且取值为域名。
func TestBunClientHelloSpec_SNI(t *testing.T) {
	raw := captureClientHello(t, "example.com")
	if hexOf := hex.EncodeToString(raw); len(hexOf) == 0 {
		t.Fatal("empty")
	}
	// 找到 extensions 段，断言第一个扩展是 server_name(0) 且包含域名。
	body := raw[9:] // 跳过 record header(5) + handshake type/len(4)
	off := 35 + int(body[34])
	off += 2 + (int(body[off])<<8 | int(body[off+1]))
	off += 1 + int(body[off])
	off += 2 // ext total len
	if int(body[off])<<8|int(body[off+1]) != 0 {
		t.Fatalf("first extension is not server_name: %x", body[off:off+2])
	}
	rest := body[off:]
	if !containsBytes(rest, []byte("example.com")) {
		t.Fatalf("SNI hostname missing from ClientHello")
	}
}

func containsBytes(haystack, needle []byte) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
