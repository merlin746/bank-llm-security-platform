package contract

import (
	"errors"
	"strings"
	"testing"

	"github.com/chainwise/backend/internal/config"
	"github.com/chainwise/backend/internal/model"
)

// TestCheckAccessAllowed 合约返回 (true, "")：客户端必须原样透传合约结论。
func TestCheckAccessAllowed(t *testing.T) {
	node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
		return encodeBoolStringResult(t, true, ""), nil
	})
	client := NewAccessControlClientWithEndpoint(node.URL(), testAccessContract)

	allowed, reason, err := client.CheckAccess(testUserAddress, int(model.LevelConfidential))
	if err != nil {
		t.Fatalf("CheckAccess returned error: %v", err)
	}
	if !allowed {
		t.Error("allowed = false, want true")
	}
	if reason != "" {
		t.Errorf("reason = %q, want empty string", reason)
	}

	calls := node.Calls()
	if len(calls) != 1 {
		t.Fatalf("node received %d calls, want 1", len(calls))
	}
	call := calls[0]
	if call.To != testAccessContract {
		t.Errorf("to = %q, want %q", call.To, testAccessContract)
	}
	if call.Selector() != selectorOf(sigCheckAccess) {
		t.Errorf("selector = %x, want %x", call.Selector(), selectorOf(sigCheckAccess))
	}
	if len(call.Data) != 4+2*abiWordSize {
		t.Fatalf("calldata length = %d, want %d", len(call.Data), 4+2*abiWordSize)
	}
	address, err := decodeAddressWord(call.Data[4 : 4+abiWordSize])
	if err != nil || address != testUserAddress {
		t.Errorf("encoded address = %q, %v; want %q, nil", address, err, testUserAddress)
	}
	level, err := decodeUint8Word(call.Data[4+abiWordSize:])
	if err != nil || level != uint8(model.LevelConfidential) {
		t.Errorf("encoded data level = %d, %v; want %d, nil", level, err, model.LevelConfidential)
	}
}

// TestCheckAccessDenied 合约返回 (false, reason)：reason 必须原样返回，不能被吞掉。
func TestCheckAccessDenied(t *testing.T) {
	const wantReason = "data level exceeds user clearance"
	node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
		return encodeBoolStringResult(t, false, wantReason), nil
	})
	client := NewAccessControlClientWithEndpoint(node.URL(), testAccessContract)

	allowed, reason, err := client.CheckAccess(testUserAddress, int(model.LevelTopSecret))
	if err != nil {
		t.Fatalf("CheckAccess returned error: %v", err)
	}
	if allowed {
		t.Error("allowed = true, want false")
	}
	if reason != wantReason {
		t.Errorf("reason = %q, want %q", reason, wantReason)
	}

	calls := node.Calls()
	if len(calls) != 1 {
		t.Fatalf("node received %d calls, want 1", len(calls))
	}
	level, err := decodeUint8Word(calls[0].Data[4+abiWordSize:])
	if err != nil || level != uint8(model.LevelTopSecret) {
		t.Errorf("encoded data level = %d, %v; want %d, nil", level, err, model.LevelTopSecret)
	}
}

// TestCheckAccessContractRevert 合约 revert 时返回错误，且不能被误判成 ErrChainUnavailable。
func TestCheckAccessContractRevert(t *testing.T) {
	node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
		return "", &rpcError{
			Code:    -32000,
			Message: "execution reverted: AccessControl: user not active",
		}
	})
	client := NewAccessControlClientWithEndpoint(node.URL(), testAccessContract)

	allowed, reason, err := client.CheckAccess(testUserAddress, 1)
	if err == nil {
		t.Fatal("CheckAccess should return an error when the contract reverts")
	}
	if allowed {
		t.Error("allowed = true on revert, want false")
	}
	if reason != "" {
		t.Errorf("reason = %q on revert, want empty", reason)
	}
	if errors.Is(err, ErrChainUnavailable) {
		t.Errorf("contract revert must not be reported as ErrChainUnavailable: %v", err)
	}
	if !strings.Contains(err.Error(), "execution reverted") {
		t.Errorf("error = %q, want it to contain the revert reason", err)
	}
}

// TestCheckAccessNodeUnavailable 节点不可达：必须返回 ErrChainUnavailable，绝不能放行。
func TestCheckAccessNodeUnavailable(t *testing.T) {
	node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
		return encodeBoolStringResult(t, true, ""), nil
	})
	node.Close()

	client := NewAccessControlClientWithEndpoint(node.URL(), testAccessContract)
	allowed, reason, err := client.CheckAccess(testUserAddress, 1)
	if err == nil {
		t.Fatal("CheckAccess should fail when the node is unreachable")
	}
	if !errors.Is(err, ErrChainUnavailable) {
		t.Errorf("error = %v, want it to wrap ErrChainUnavailable", err)
	}
	if allowed {
		t.Error("unavailable chain must never be treated as allowed")
	}
	if reason != "" {
		t.Errorf("reason = %q, want empty", reason)
	}
}

// TestCheckAccessNilOrUnconfiguredClient nil 客户端 / 缺端点 / 缺合约地址都不允许 panic 或放行。
func TestCheckAccessNilOrUnconfiguredClient(t *testing.T) {
	var nilClient *AccessControlClient

	cases := []struct {
		name   string
		client *AccessControlClient
	}{
		{"nil receiver", nilClient},
		{"nil config", NewAccessControlClient(nil)},
		{"empty endpoint", NewAccessControlClient(&config.FiscoConfig{
			AccessControlContract: testAccessContract,
		})},
		{"empty contract address", NewAccessControlClient(&config.FiscoConfig{
			NodeEndpoint: "http://127.0.0.1:1",
		})},
		{"nil endpoint via WithEndpoint", NewAccessControlClientWithEndpoint("", testAccessContract)},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			allowed, reason, err := c.client.CheckAccess(testUserAddress, 1)
			if err == nil {
				t.Fatal("CheckAccess should fail for an unconfigured client")
			}
			if !errors.Is(err, ErrChainUnavailable) {
				t.Errorf("error = %v, want it to wrap ErrChainUnavailable", err)
			}
			if allowed {
				t.Error("unconfigured client must never return allowed=true")
			}
			if reason != "" {
				t.Errorf("reason = %q, want empty", reason)
			}
		})
	}
}

// TestCheckAccessRejectsInvalidInput 输入错误应在本地拒绝，不能当成链不可用，也不应发请求。
func TestCheckAccessRejectsInvalidInput(t *testing.T) {
	node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
		return encodeBoolStringResult(t, true, ""), nil
	})
	client := NewAccessControlClientWithEndpoint(node.URL(), testAccessContract)

	cases := []struct {
		name  string
		addr  string
		level int
	}{
		{"invalid address", "0xoperator001", 1},
		{"negative data level", testUserAddress, -1},
		{"data level overflows uint8", testUserAddress, 256},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			allowed, _, err := client.CheckAccess(c.addr, c.level)
			if err == nil {
				t.Fatal("CheckAccess should reject invalid input")
			}
			if allowed {
				t.Error("invalid input must not return allowed=true")
			}
			if errors.Is(err, ErrChainUnavailable) {
				t.Errorf("input validation error must not be classified as ErrChainUnavailable: %v", err)
			}
		})
	}

	if calls := node.Calls(); len(calls) != 0 {
		t.Errorf("node received %d calls for invalid input, want 0", len(calls))
	}
}

// TestCheckAccessMalformedResult 节点返回的 ABI 数据不足时必须报错，不能 panic/误判。
func TestCheckAccessMalformedResult(t *testing.T) {
	node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
		return "0x", nil
	})
	client := NewAccessControlClientWithEndpoint(node.URL(), testAccessContract)

	allowed, _, err := client.CheckAccess(testUserAddress, 1)
	if err == nil {
		t.Fatal("CheckAccess should fail on an empty ABI result")
	}
	if allowed {
		t.Error("malformed result must not return allowed=true")
	}
}

// TestNewAccessControlClientUsesConfig 原构造函数必须继续生效（从 FiscoConfig 读取端点与合约地址）。
func TestNewAccessControlClientUsesConfig(t *testing.T) {
	node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
		return encodeBoolStringResult(t, true, ""), nil
	})
	client := NewAccessControlClient(&config.FiscoConfig{
		NodeEndpoint:          node.URL(),
		AccessControlContract: testAccessContract,
	})

	if _, _, err := client.CheckAccess(testUserAddress, 1); err != nil {
		t.Fatalf("CheckAccess returned error: %v", err)
	}
	calls := node.Calls()
	if len(calls) != 1 {
		t.Fatalf("node received %d calls, want 1", len(calls))
	}
	if calls[0].To != testAccessContract {
		t.Errorf("to = %q, want %q", calls[0].To, testAccessContract)
	}
}

// TestGetUserInfo 校验 getUserInfo 静态返回值元组到 model.UserPermission 的映射。
func TestGetUserInfo(t *testing.T) {
	cases := []struct {
		name   string
		role   uint8
		level  uint8
		active bool
	}{
		{"admin active", uint8(model.RoleAdmin), uint8(model.LevelTopSecret), true},
		{"operator inactive", uint8(model.RoleOperator), uint8(model.LevelConfidential), false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			result := encodeStaticWordsResult(t,
				encodeUint8(c.role), encodeUint8(c.level), encodeBool(c.active))
			node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
				return result, nil
			})
			client := NewAccessControlClientWithEndpoint(node.URL(), testAccessContract)

			perm, err := client.GetUserInfo(testUserAddress)
			if err != nil {
				t.Fatalf("GetUserInfo returned error: %v", err)
			}
			if perm.Address != testUserAddress {
				t.Errorf("address = %q, want %q", perm.Address, testUserAddress)
			}
			if perm.Role != model.UserRole(c.role) {
				t.Errorf("role = %d, want %d", perm.Role, c.role)
			}
			if perm.MaxAccessLevel != model.DataLevel(c.level) {
				t.Errorf("max level = %d, want %d", perm.MaxAccessLevel, c.level)
			}
			if perm.Active != c.active {
				t.Errorf("active = %v, want %v", perm.Active, c.active)
			}

			calls := node.Calls()
			if len(calls) != 1 {
				t.Fatalf("node received %d calls, want 1", len(calls))
			}
			if calls[0].Selector() != selectorOf(sigGetUserInfo) {
				t.Errorf("selector = %x, want %x", calls[0].Selector(), selectorOf(sigGetUserInfo))
			}
			address, err := decodeAddressWord(calls[0].Data[4:])
			if err != nil || address != testUserAddress {
				t.Errorf("encoded address = %q, %v; want %q, nil", address, err, testUserAddress)
			}
		})
	}
}

// TestGetUserInfoRejectsInvalidEnum 合约返回越界 enum 时不静默映射成未知角色。
func TestGetUserInfoRejectsInvalidEnum(t *testing.T) {
	cases := []struct {
		name  string
		words []byte
	}{
		{"role out of range", concatWords(encodeUint8(9), encodeUint8(2), encodeBool(true))},
		{"level out of range", concatWords(encodeUint8(2), encodeUint8(9), encodeBool(true))},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			result := hexResult(c.words)
			node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
				return result, nil
			})
			client := NewAccessControlClientWithEndpoint(node.URL(), testAccessContract)

			if _, err := client.GetUserInfo(testUserAddress); err == nil {
				t.Error("GetUserInfo should reject an out-of-range enum value")
			}
		})
	}
}

func TestGetUserInfoRejectsMalformedResult(t *testing.T) {
	node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
		return hexResult([]byte{0x01, 0x02}), nil
	})
	client := NewAccessControlClientWithEndpoint(node.URL(), testAccessContract)

	if _, err := client.GetUserInfo(testUserAddress); err == nil {
		t.Error("GetUserInfo should fail when the ABI result is too short")
	}
}

// TestAccessControlWriteRequiresSigner 写接口在没配签名器时必须显式失败。
//
// 这条是写路径的安全底线：没配签名器 = 链上什么都没发生，
// 此时返回成功会让上层以为权限已经改过了。
func TestAccessControlWriteRequiresSigner(t *testing.T) {
	client := NewAccessControlClientWithEndpoint("http://127.0.0.1:1", testAccessContract)

	err := client.RegisterUser(testUserAddress, model.RoleOperator, model.LevelConfidential)
	if !errors.Is(err, ErrSignerUnavailable) {
		t.Errorf("RegisterUser error = %v, want ErrSignerUnavailable", err)
	}

	users, err := client.BatchLoadUsers()
	if err == nil || !strings.Contains(err.Error(), "not implemented") {
		t.Errorf("BatchLoadUsers error = %v, want an explicit not implemented error", err)
	}
	if users != nil {
		t.Errorf("BatchLoadUsers returned %d fake users, want nil", len(users))
	}
}

// recordingSigner 记录被调用的合约与方法参数，用来验证写路径的调用形状。
type recordingSigner struct {
	called    int
	to        string
	signature string
	args      []string
	err       error
}

func (s *recordingSigner) Send(to, signature string, args ...string) (*TxReceipt, error) {
	s.called++
	s.to = to
	s.signature = signature
	s.args = args
	if s.err != nil {
		return nil, s.err
	}
	return &TxReceipt{Hash: "0xabc", Status: 1}, nil
}

// TestRegisterUserSendsOnChainTransaction 注入签名器后，写路径调用合约的 registerUser。
func TestRegisterUserSendsOnChainTransaction(t *testing.T) {
	signer := &recordingSigner{}
	client := NewAccessControlClientWithEndpoint("http://127.0.0.1:1", testAccessContract).
		WithWriteSigner(signer)

	if err := client.RegisterUser(testUserAddress, model.RoleOperator, model.LevelConfidential); err != nil {
		t.Fatalf("RegisterUser failed: %v", err)
	}

	if signer.called != 1 {
		t.Fatalf("signer called %d times, want 1", signer.called)
	}
	if signer.to != testAccessContract {
		t.Errorf("send to = %q, want contract %q", signer.to, testAccessContract)
	}
	if signer.signature != sigRegisterUser {
		t.Errorf("signature = %q, want %q", signer.signature, sigRegisterUser)
	}
	want := []string{testUserAddress, "2", "2"} // RoleOperator=2, LevelConfidential=2
	if len(signer.args) != len(want) {
		t.Fatalf("args = %v, want %v", signer.args, want)
	}
	for i := range want {
		if signer.args[i] != want[i] {
			t.Errorf("args[%d] = %q, want %q", i, signer.args[i], want[i])
		}
	}
}

// TestRegisterUserRejectsInvalidInput 非法入参不该白白广播一笔失败交易。
func TestRegisterUserRejectsInvalidInput(t *testing.T) {
	signer := &recordingSigner{}
	client := NewAccessControlClientWithEndpoint("http://127.0.0.1:1", testAccessContract).
		WithWriteSigner(signer)

	if err := client.RegisterUser(testUserAddress, model.RoleNone, model.LevelPublic); err == nil {
		t.Error("RegisterUser should reject role NONE")
	}
	if err := client.RegisterUser(testUserAddress, model.RoleOperator, model.DataLevel(9)); err == nil {
		t.Error("RegisterUser should reject an out-of-range data level")
	}
	if err := client.RegisterUser("not-an-address", model.RoleOperator, model.LevelPublic); err == nil {
		t.Error("RegisterUser should reject a malformed address")
	}
	if signer.called != 0 {
		t.Errorf("signer called %d times for invalid input, want 0", signer.called)
	}
}

func TestNilAccessControlClientWriteMethods(t *testing.T) {
	var client *AccessControlClient

	if err := client.RegisterUser(testUserAddress, model.RoleOperator, model.LevelConfidential); !errors.Is(err, ErrChainUnavailable) {
		t.Errorf("RegisterUser error = %v, want ErrChainUnavailable", err)
	}
	if users, err := client.BatchLoadUsers(); !errors.Is(err, ErrChainUnavailable) || users != nil {
		t.Errorf("BatchLoadUsers = %v, %v; want nil, ErrChainUnavailable", users, err)
	}
}
