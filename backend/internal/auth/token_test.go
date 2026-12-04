package auth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// testSecret 只用于单元测试，不可复用到任何真实环境。
const testSecret = "unit-test-secret-do-not-use-in-production"

func newTestSigner(t *testing.T) *Signer {
	t.Helper()
	return NewSigner([]byte(testSecret), time.Hour)
}

func mustIssue(t *testing.T, s *Signer, claims Claims) string {
	t.Helper()
	token, err := s.Issue(claims)
	if err != nil {
		t.Fatalf("Issue(%+v) error = %v", claims, err)
	}
	return token
}

// splitValid 把合法 token 拆成两段，供构造畸形输入使用。
func splitValid(t *testing.T, token string) (payload, signature string) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		t.Fatalf("token %q does not have exactly 2 parts", token)
	}
	return parts[0], parts[1]
}

// signRaw 直接对任意 payload 签名，用于构造"签名有效但声明非法"的用例。
// 生产代码不会这样用，测试在包内，可以直接访问未导出的 sign/encodeSegment。
func signRaw(s *Signer, payload []byte) string {
	return encodeSegment(payload) + "." + encodeSegment(s.sign(payload))
}

// tamperPayload 保持原签名不变，改写 payload 里的 Subject——这正是攻击者
// 想做的"把 alice 改成 mallory"，没有密钥时必然验签失败。
func tamperPayload(t *testing.T, token string) string {
	t.Helper()
	payloadPart, signaturePart := splitValid(t, token)

	raw, err := base64.RawURLEncoding.DecodeString(payloadPart)
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	var claims Claims
	if err := json.Unmarshal(raw, &claims); err != nil {
		t.Fatalf("unmarshal claims: %v", err)
	}
	claims.Subject = "mallory"

	mutated, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal mutated claims: %v", err)
	}
	return encodeSegment(mutated) + "." + signaturePart
}

// tamperSignature 翻转签名的第一个字节，再按原编码拼回去。
func tamperSignature(t *testing.T, token string) string {
	t.Helper()
	payloadPart, signaturePart := splitValid(t, token)

	signature, err := base64.RawURLEncoding.DecodeString(signaturePart)
	if err != nil {
		t.Fatalf("decode signature: %v", err)
	}
	if len(signature) == 0 {
		t.Fatal("empty signature")
	}
	signature[0] ^= 0xFF

	return payloadPart + "." + encodeSegment(signature)
}

// TestIssueVerifyRoundTrip 覆盖签发 → 校验的主路径：Claims 必须逐字段一致，
// token 必须符合 "base64url.base64url" 且不带 padding。
func TestIssueVerifyRoundTrip(t *testing.T) {
	signer := newTestSigner(t)

	now := time.Now().Unix()
	want := Claims{
		Subject:   "teller_01",
		Role:      "普通柜员",
		DataLevel: "L2",
		IssuedAt:  now,
		ExpiresAt: now + int64(time.Hour/time.Second),
	}

	token := mustIssue(t, signer, want)

	if got := strings.Count(token, "."); got != 1 {
		t.Fatalf("token %q has %d dots, want 1", token, got)
	}
	if strings.ContainsAny(token, "=+/") {
		t.Errorf("token %q must be unpadded base64url", token)
	}
	// token 只是签名，不是加密；但 payload 必须是 base64，不能出现明文身份。
	if strings.Contains(token, want.Subject) {
		t.Errorf("token %q leaks subject in plaintext", token)
	}

	// 首尾空白应被忽略，调用方可以把请求头原样传进来。
	got, err := signer.Verify("  " + token + "  ")
	if err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	if got != want {
		t.Errorf("Verify() claims = %+v, want %+v", got, want)
	}
}

// TestIssueStampsTimestamps 未指定时间时，Issue 应填 now 与 now+ttl。
func TestIssueStampsTimestamps(t *testing.T) {
	const ttl = 90 * time.Minute
	signer := NewSigner([]byte(testSecret), ttl)

	before := time.Now().Unix()
	token := mustIssue(t, signer, Claims{
		Subject:   "risk_01",
		Role:      "风控审核员",
		DataLevel: "L3",
	})

	claims, err := signer.Verify(token)
	if err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	if claims.IssuedAt < before {
		t.Errorf("IssuedAt = %d, want >= %d", claims.IssuedAt, before)
	}
	if got, want := claims.ExpiresAt-claims.IssuedAt, int64(ttl/time.Second); got != want {
		t.Errorf("ttl in token = %ds, want %ds", got, want)
	}
}

// TestIssueRequiresSubject 没有主体的 token 无法表示调用者，签发阶段就应报错。
func TestIssueRequiresSubject(t *testing.T) {
	signer := newTestSigner(t)
	if _, err := signer.Issue(Claims{Role: "管理员", DataLevel: "L4"}); err == nil {
		t.Fatal("Issue() with empty subject should return an error")
	}
}

// TestNewSignerRejectsEmptySecret 空密钥必须 panic 并给出明确信息，
// 不允许构造出一个"谁都能签"的签名器。
func TestNewSignerRejectsEmptySecret(t *testing.T) {
	cases := []struct {
		name   string
		secret []byte
	}{
		{name: "nil secret", secret: nil},
		{name: "empty secret", secret: []byte{}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatal("NewSigner() with empty secret must panic")
				}
				if !strings.Contains(fmt.Sprint(r), "secret") {
					t.Fatalf("panic = %v, want a message mentioning secret", r)
				}
			}()

			NewSigner(tc.secret, time.Hour)
		})
	}
}

// TestSignerCopiesSecret 创建后修改调用方的 secret 切片，不应影响签名结果。
func TestSignerCopiesSecret(t *testing.T) {
	secret := []byte(testSecret)
	signer := NewSigner(secret, time.Hour)
	token := mustIssue(t, signer, Claims{Subject: "alice"})

	for i := range secret {
		secret[i] = 'x'
	}

	if _, err := signer.Verify(token); err != nil {
		t.Fatalf("Verify() after caller mutated secret = %v, want nil", err)
	}
}

// TestVerifyErrors 是校验失败路径的表驱动用例。
//
// wantErr 使用哨兵错误，确保上层能稳定地区分"401 空 token / 401 无效 / 401 过期"，
// 而不是依赖错误字符串。
func TestVerifyErrors(t *testing.T) {
	signer := newTestSigner(t)
	valid := mustIssue(t, signer, Claims{Subject: "alice", Role: "管理员", DataLevel: "L4"})
	payloadPart, signaturePart := splitValid(t, valid)

	otherSigner := NewSigner([]byte("another-secret-for-tests"), time.Hour)
	otherToken := mustIssue(t, otherSigner, Claims{Subject: "alice", Role: "管理员", DataLevel: "L4"})

	expired := mustIssue(t, signer, Claims{
		Subject:   "alice",
		Role:      "管理员",
		DataLevel: "L4",
		ExpiresAt: time.Now().Add(-time.Minute).Unix(),
	})

	future := time.Now().Add(time.Hour).Unix()

	cases := []struct {
		name    string
		token   string
		wantErr error
	}{
		{name: "空 token", token: "", wantErr: ErrEmptyToken},
		{name: "纯空白 token", token: " \t\n ", wantErr: ErrEmptyToken},
		{name: "没有点号", token: "abcdef", wantErr: ErrInvalidToken},
		{name: "点号在开头", token: "." + signaturePart, wantErr: ErrInvalidToken},
		{name: "点号在结尾", token: payloadPart + ".", wantErr: ErrInvalidToken},
		{name: "多个点号", token: valid + ".extra", wantErr: ErrInvalidToken},
		{name: "payload 非法 base64", token: "!!!." + signaturePart, wantErr: ErrInvalidToken},
		{name: "签名非法 base64", token: payloadPart + ".!!!", wantErr: ErrInvalidToken},
		{
			name:    "签名长度不正确",
			token:   payloadPart + "." + encodeSegment([]byte{0x01, 0x02, 0x03}),
			wantErr: ErrInvalidToken,
		},
		{name: "篡改 payload（改 subject）", token: tamperPayload(t, valid), wantErr: ErrInvalidToken},
		{name: "篡改签名", token: tamperSignature(t, valid), wantErr: ErrInvalidToken},
		{name: "不同 secret 签发", token: otherToken, wantErr: ErrInvalidToken},
		{name: "过期 token", token: expired, wantErr: ErrTokenExpired},
		// 先验签、后看过期：签名不匹配的"过期 token"必须报无效，不能泄露过期信息。
		{name: "过期且签名无效", token: tamperPayload(t, expired), wantErr: ErrInvalidToken},
		{name: "payload 不是 JSON", token: signRaw(signer, []byte("not-json")), wantErr: ErrInvalidToken},
		{
			name:    "payload 缺少 subject",
			token:   signRaw(signer, []byte(fmt.Sprintf(`{"role":"管理员","exp":%d}`, future))),
			wantErr: ErrInvalidToken,
		},
		{
			name:    "payload 缺少 exp",
			token:   signRaw(signer, []byte(`{"sub":"alice","role":"管理员"}`)),
			wantErr: ErrInvalidToken,
		},
		{
			name:    "payload exp 为零",
			token:   signRaw(signer, []byte(`{"sub":"alice","exp":0}`)),
			wantErr: ErrInvalidToken,
		},
		{
			name:    "payload 超过长度上限",
			token:   strings.Repeat("a", maxTokenSize+1),
			wantErr: ErrInvalidToken,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claims, err := signer.Verify(tc.token)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Verify() error = %v, want %v", err, tc.wantErr)
			}
			if claims != (Claims{}) {
				t.Errorf("Verify() claims = %+v, want zero value on error", claims)
			}
		})
	}
}

// TestNilSignerReturnsError nil *Signer 不应 panic，而是返回可诊断的错误。
func TestNilSignerReturnsError(t *testing.T) {
	var signer *Signer

	if _, err := signer.Verify("a.b"); !errors.Is(err, errNilSigner) {
		t.Errorf("nil Signer.Verify() error = %v, want errNilSigner", err)
	}
	if _, err := signer.Issue(Claims{Subject: "alice"}); !errors.Is(err, errNilSigner) {
		t.Errorf("nil Signer.Issue() error = %v, want errNilSigner", err)
	}
}
