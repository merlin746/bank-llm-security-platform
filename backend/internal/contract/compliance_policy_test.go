package contract

import (
	"bytes"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/chainwise/backend/internal/config"
	"github.com/chainwise/backend/internal/model"
)

// encodePolicyVersionResult 按 public mapping getter 的 ABI 布局构造 versions(uint256) 返回值：
// 6 个 head 字（versionId、description 偏移、rootHash、effectiveTimestamp、proposer、enacted），
// 后面跟 description 的尾部（长度 + 数据 + padding）。
func encodePolicyVersionResult(t *testing.T, versionID uint64, description string,
	rootHash []byte, effectiveTimestamp uint64, proposer string, enacted bool) string {
	t.Helper()

	rootWord, err := encodeBytes32(rootHash)
	if err != nil {
		t.Fatalf("encode rulesRootHash: %v", err)
	}
	proposerWord, err := encodeAddress(proposer)
	if err != nil {
		t.Fatalf("encode proposer: %v", err)
	}

	data, err := encodeArgs(
		staticArg(encodeUint64(versionID)),
		dynamicArg(encodeString(description)),
		staticArg(rootWord),
		staticArg(encodeUint64(effectiveTimestamp)),
		staticArg(proposerWord),
		staticArg(encodeBool(enacted)),
	)
	if err != nil {
		t.Fatalf("encode policy version result: %v", err)
	}
	return hexResult(data)
}

func TestGetActiveVersion(t *testing.T) {
	const (
		versionID          = uint64(3)
		description        = "v3 合规策略"
		effectiveTimestamp = uint64(1700000123)
		proposer           = "0x2222222222222222222222222222222222222222"
	)
	rootHash := bytes.Repeat([]byte{0xab}, abiWordSize)
	versionResult := encodePolicyVersionResult(t, versionID, description,
		rootHash, effectiveTimestamp, proposer, true)

	node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
		switch call.Selector() {
		case selectorOf(sigCurrentVersionID):
			return hexResult(encodeUint64(versionID)), nil
		case selectorOf(sigVersions):
			return versionResult, nil
		default:
			t.Errorf("unexpected selector %x", call.Selector())
			return "", &rpcError{Code: -32601, Message: "method not found"}
		}
	})
	client := NewCompliancePolicyClientWithEndpoint(node.URL(), testComplianceContract)

	version, err := client.GetActiveVersion()
	if err != nil {
		t.Fatalf("GetActiveVersion returned error: %v", err)
	}
	if version.VersionID != versionID {
		t.Errorf("version id = %d, want %d", version.VersionID, versionID)
	}
	if version.Description != description {
		t.Errorf("description = %q, want %q", version.Description, description)
	}
	if version.RulesRootHash != "0x"+hex.EncodeToString(rootHash) {
		t.Errorf("rules root hash = %q, want 0x%x", version.RulesRootHash, rootHash)
	}
	if version.EffectiveTimestamp != effectiveTimestamp {
		t.Errorf("effective timestamp = %d, want %d", version.EffectiveTimestamp, effectiveTimestamp)
	}
	if !version.Enacted {
		t.Error("enacted = false, want true")
	}

	calls := node.Calls()
	if len(calls) != 2 {
		t.Fatalf("node received %d calls, want 2 (currentVersionId + versions)", len(calls))
	}
	if calls[0].Selector() != selectorOf(sigCurrentVersionID) {
		t.Errorf("first selector = %x, want %x", calls[0].Selector(), selectorOf(sigCurrentVersionID))
	}
	if calls[1].Selector() != selectorOf(sigVersions) {
		t.Errorf("second selector = %x, want %x", calls[1].Selector(), selectorOf(sigVersions))
	}
	if len(calls[1].Data) != 4+abiWordSize {
		t.Fatalf("versions calldata length = %d, want %d", len(calls[1].Data), 4+abiWordSize)
	}
	arg, err := decodeUint64Word(calls[1].Data[4:])
	if err != nil || arg != versionID {
		t.Errorf("versions argument = %d, %v; want %d, nil", arg, err, versionID)
	}
	for i, call := range calls {
		if call.To != testComplianceContract {
			t.Errorf("call %d to = %q, want %q", i, call.To, testComplianceContract)
		}
	}
}

// TestGetActiveVersionNoActiveVersion currentVersionId == 0 是合约初始状态，
// 应返回明确错误而不是伪造一个 v1。
func TestGetActiveVersionNoActiveVersion(t *testing.T) {
	node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
		if call.Selector() != selectorOf(sigCurrentVersionID) {
			t.Errorf("unexpected selector %x", call.Selector())
		}
		return hexResult(encodeUint64(0)), nil
	})
	client := NewCompliancePolicyClientWithEndpoint(node.URL(), testComplianceContract)

	_, err := client.GetActiveVersion()
	if err == nil {
		t.Fatal("GetActiveVersion should fail when currentVersionId is 0")
	}
	if errors.Is(err, ErrChainUnavailable) {
		t.Errorf("no active version must not be reported as ErrChainUnavailable: %v", err)
	}
	if !strings.Contains(err.Error(), "no active policy version") {
		t.Errorf("error = %q, want it to mention no active policy version", err)
	}
	if calls := node.Calls(); len(calls) != 1 {
		t.Errorf("node received %d calls, want 1 (versions should not be queried)", len(calls))
	}
}

// TestGetActiveVersionRejectsVersionMismatch 节点返回的版本号与查询参数不一致时拒绝，
// 避免把错误的版本当成当前生效版本。
func TestGetActiveVersionRejectsVersionMismatch(t *testing.T) {
	rootHash := bytes.Repeat([]byte{0x01}, abiWordSize)
	wrongVersion := encodePolicyVersionResult(t, 4, "v4", rootHash, 1700000000,
		"0x2222222222222222222222222222222222222222", false)

	node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
		switch call.Selector() {
		case selectorOf(sigCurrentVersionID):
			return hexResult(encodeUint64(3)), nil
		case selectorOf(sigVersions):
			return wrongVersion, nil
		default:
			t.Errorf("unexpected selector %x", call.Selector())
			return "", &rpcError{Code: -32601, Message: "method not found"}
		}
	})
	client := NewCompliancePolicyClientWithEndpoint(node.URL(), testComplianceContract)

	if _, err := client.GetActiveVersion(); err == nil {
		t.Fatal("GetActiveVersion should reject a mismatched version id")
	}
}

func TestGetActiveRuleIDs(t *testing.T) {
	t.Run("non-empty", func(t *testing.T) {
		rules := []string{"RULE_ADS_001", "RULE_INVEST_001", "RULE_PRIVACY_001"}
		rulesResult := hexResult(buildStringArray(t, rules))

		node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
			if call.Selector() != selectorOf(sigGetActiveRuleIDs) {
				t.Errorf("unexpected selector %x", call.Selector())
			}
			return rulesResult, nil
		})
		client := NewCompliancePolicyClientWithEndpoint(node.URL(), testComplianceContract)

		got, err := client.GetActiveRuleIDs()
		if err != nil {
			t.Fatalf("GetActiveRuleIDs returned error: %v", err)
		}
		if len(got) != len(rules) {
			t.Fatalf("got %d rules, want %d", len(got), len(rules))
		}
		for i := range rules {
			if got[i] != rules[i] {
				t.Errorf("rule[%d] = %q, want %q", i, got[i], rules[i])
			}
		}

		calls := node.Calls()
		if len(calls) != 1 {
			t.Fatalf("node received %d calls, want 1", len(calls))
		}
		if len(calls[0].Data) != 4 {
			t.Errorf("calldata length = %d, want 4 (no arguments)", len(calls[0].Data))
		}
	})

	t.Run("empty", func(t *testing.T) {
		node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
			return hexResult(buildStringArray(t, nil)), nil
		})
		client := NewCompliancePolicyClientWithEndpoint(node.URL(), testComplianceContract)

		got, err := client.GetActiveRuleIDs()
		if err != nil {
			t.Fatalf("GetActiveRuleIDs returned error: %v", err)
		}
		if got == nil || len(got) != 0 {
			t.Errorf("rules = %#v, want non-nil empty slice", got)
		}
	})
}

func TestGetPolicyForCache(t *testing.T) {
	const versionID = uint64(2)
	rootHash := bytes.Repeat([]byte{0x0f}, abiWordSize)
	rules := []string{"RULE_ADS_001"}
	versionResult := encodePolicyVersionResult(t, versionID, "v2", rootHash, 1700000000,
		"0x2222222222222222222222222222222222222222", true)
	rulesResult := hexResult(buildStringArray(t, rules))

	node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
		switch call.Selector() {
		case selectorOf(sigCurrentVersionID):
			return hexResult(encodeUint64(versionID)), nil
		case selectorOf(sigVersions):
			return versionResult, nil
		case selectorOf(sigGetActiveRuleIDs):
			return rulesResult, nil
		default:
			t.Errorf("unexpected selector %x", call.Selector())
			return "", &rpcError{Code: -32601, Message: "method not found"}
		}
	})
	client := NewCompliancePolicyClientWithEndpoint(node.URL(), testComplianceContract)

	cached, err := client.GetPolicyForCache()
	if err != nil {
		t.Fatalf("GetPolicyForCache returned error: %v", err)
	}
	version, ok := cached["version"].(*model.PolicyVersionInfo)
	if !ok || version == nil {
		t.Fatalf("cache version = %#v, want *model.PolicyVersionInfo", cached["version"])
	}
	if version.VersionID != versionID {
		t.Errorf("cached version id = %d, want %d", version.VersionID, versionID)
	}
	cachedRules, ok := cached["rules"].([]string)
	if !ok {
		t.Fatalf("cache rules = %#v, want []string", cached["rules"])
	}
	if len(cachedRules) != 1 || cachedRules[0] != rules[0] {
		t.Errorf("cached rules = %#v, want %#v", cachedRules, rules)
	}
}

// TestCompliancePolicyUnavailable 节点不可达时所有读方法都必须返回 ErrChainUnavailable。
func TestCompliancePolicyUnavailable(t *testing.T) {
	node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
		return "0x", nil
	})
	node.Close()
	client := NewCompliancePolicyClientWithEndpoint(node.URL(), testComplianceContract)

	if _, err := client.GetActiveVersion(); !errors.Is(err, ErrChainUnavailable) {
		t.Errorf("GetActiveVersion error = %v, want ErrChainUnavailable", err)
	}
	if _, err := client.GetActiveRuleIDs(); !errors.Is(err, ErrChainUnavailable) {
		t.Errorf("GetActiveRuleIDs error = %v, want ErrChainUnavailable", err)
	}
	if _, err := client.GetPolicyForCache(); !errors.Is(err, ErrChainUnavailable) {
		t.Errorf("GetPolicyForCache error = %v, want ErrChainUnavailable", err)
	}
}

func TestCompliancePolicyNilOrUnconfiguredClient(t *testing.T) {
	var nilClient *CompliancePolicyClient

	cases := []struct {
		name   string
		client *CompliancePolicyClient
	}{
		{"nil receiver", nilClient},
		{"nil config", NewCompliancePolicyClient(nil)},
		{"empty endpoint", NewCompliancePolicyClient(&config.FiscoConfig{
			CompliancePolicyContract: testComplianceContract,
		})},
		{"empty contract address", NewCompliancePolicyClient(&config.FiscoConfig{
			NodeEndpoint: "http://127.0.0.1:1",
		})},
		{"nil endpoint via WithEndpoint", NewCompliancePolicyClientWithEndpoint("", testComplianceContract)},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := c.client.GetActiveVersion(); !errors.Is(err, ErrChainUnavailable) {
				t.Errorf("GetActiveVersion error = %v, want ErrChainUnavailable", err)
			}
			if _, err := c.client.GetActiveRuleIDs(); !errors.Is(err, ErrChainUnavailable) {
				t.Errorf("GetActiveRuleIDs error = %v, want ErrChainUnavailable", err)
			}
		})
	}
}

func TestCompliancePolicyMalformedResults(t *testing.T) {
	t.Run("short version result", func(t *testing.T) {
		node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
			if call.Selector() == selectorOf(sigCurrentVersionID) {
				return hexResult(encodeUint64(1)), nil
			}
			return "0x", nil
		})
		client := NewCompliancePolicyClientWithEndpoint(node.URL(), testComplianceContract)

		if _, err := client.GetActiveVersion(); err == nil {
			t.Error("GetActiveVersion should fail on a truncated versions() result")
		}
	})

	t.Run("short rules result", func(t *testing.T) {
		node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
			return "0x", nil
		})
		client := NewCompliancePolicyClientWithEndpoint(node.URL(), testComplianceContract)

		if _, err := client.GetActiveRuleIDs(); err == nil {
			t.Error("GetActiveRuleIDs should fail on a truncated string[] result")
		}
	})

	t.Run("current version overflows uint64", func(t *testing.T) {
		overflow := make([]byte, abiWordSize)
		overflow[abiWordSize-9] = 1 // 2^64

		node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
			return hexResult(overflow), nil
		})
		client := NewCompliancePolicyClientWithEndpoint(node.URL(), testComplianceContract)

		if _, err := client.GetActiveVersion(); err == nil {
			t.Error("GetActiveVersion should reject a currentVersionId that overflows uint64")
		}
	})
}
