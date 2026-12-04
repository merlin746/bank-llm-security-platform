package contract

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"strings"
	"testing"
)

// ==================== Keccak-256 / 选择子 ====================

// TestKeccak256KnownVectors 用公认的 Keccak-256 向量验证实现本身。
// 关键点：以太坊用 LegacyKeccak256，不是 FIPS-202 SHA3-256；用错 padding 会得到不同结果。
func TestKeccak256KnownVectors(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "empty",
			input: "",
			want:  "c5d2460186f7233c927e7db2dcc703c0e500b653ca82273b7bfad8045d85a470",
		},
		{
			name:  "abc",
			input: "abc",
			want:  "4e03657aea45a94fc7d47ba826c8d667c0d1e6e33a64a036ec44f58fa12d6c45",
		},
		{
			name:  "erc20 transfer signature",
			input: "transfer(address,uint256)",
			want:  "a9059cbb2ab09eb219583f4a59a5d0623ade346d962bcd4e46b11da047c9049b",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := hex.EncodeToString(keccak256([]byte(c.input)))
			if got != c.want {
				t.Errorf("keccak256(%q) = %s, want %s", c.input, got, c.want)
			}
		})
	}
}

// TestKeccak256SelectorKnownVectors 用公开的 ERC-20 选择子验证 selector = keccak[:4]。
// 这些向量不依赖本仓库的任何实现，能独立证明 keccak + 截断这一步是对的。
func TestKeccak256SelectorKnownVectors(t *testing.T) {
	cases := []struct {
		sig  string
		want string
	}{
		{"transfer(address,uint256)", "a9059cbb"},
		{"balanceOf(address)", "70a08231"},
		{"approve(address,uint256)", "095ea7b3"},
		{"totalSupply()", "18160ddd"},
	}

	for _, c := range cases {
		got := hex.EncodeToString(keccak256Selector(c.sig))
		if got != c.want {
			t.Errorf("selector(%s) = %s, want %s", c.sig, got, c.want)
		}
	}
}

// TestContractSelectors 固定本项目用到的选择子，防止签名被误改。
// 期望值由已通过公知向量验证的 keccak256Selector 计算得到。
func TestContractSelectors(t *testing.T) {
	cases := []struct {
		sig  string
		want string
	}{
		{sigCheckAccess, "0330dc06"},
		{sigGetUserInfo, "6386c1c7"},
		{sigCurrentVersionID, "db3f312a"},
		{sigVersions, "87aee00e"},
		{sigGetActiveRuleIDs, "92a4ef08"},
	}

	for _, c := range cases {
		got := hex.EncodeToString(keccak256Selector(c.sig))
		if len(got) != 8 {
			t.Errorf("selector(%s) should be 4 bytes, got %s", c.sig, got)
		}
		if c.want != "" && got != c.want {
			t.Errorf("selector(%s) = %s, want %s", c.sig, got, c.want)
		}
	}
}

// ==================== 编码 ====================

const testAddressHex = "1111111111111111111111111111111111111111"

func TestEncodeAddress(t *testing.T) {
	want := strings.Repeat("0", 24) + testAddressHex

	for _, in := range []string{
		"0x" + testAddressHex,
		testAddressHex,
		"0x" + strings.ToUpper(testAddressHex),
	} {
		word, err := encodeAddress(in)
		if err != nil {
			t.Errorf("encodeAddress(%q) returned error: %v", in, err)
			continue
		}
		if got := hex.EncodeToString(word); got != want {
			t.Errorf("encodeAddress(%q) = %s, want %s", in, got, want)
		}
	}

	invalid := []string{
		"",
		"0x",
		"0x1234",
		testAddressHex + "00",
		"0x" + strings.Repeat("g", 40),
		"0x" + strings.Repeat("1", 39),
	}
	for _, in := range invalid {
		if _, err := encodeAddress(in); err == nil {
			t.Errorf("encodeAddress(%q) should fail", in)
		}
	}
}

func TestEncodeUintValues(t *testing.T) {
	if got := hex.EncodeToString(encodeUint8(0)); got != strings.Repeat("0", 64) {
		t.Errorf("encodeUint8(0) = %s, want zero word", got)
	}

	word := encodeUint8(255)
	if !isAllZero(word[:31]) || word[31] != 0xff {
		t.Errorf("encodeUint8(255) = %x, want trailing ff", word)
	}

	if got := hex.EncodeToString(encodeUint64(0x0102030405060708)); got != strings.Repeat("0", 48)+"0102030405060708" {
		t.Errorf("encodeUint64 = %s", got)
	}

	one, err := encodeUint256(big.NewInt(1))
	if err != nil {
		t.Fatalf("encodeUint256(1) returned error: %v", err)
	}
	if !bytes.Equal(one, encodeUint64(1)) {
		t.Errorf("encodeUint256(1) = %x, want %x", one, encodeUint64(1))
	}

	maxUint256 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	maxWord, err := encodeUint256(maxUint256)
	if err != nil {
		t.Fatalf("encodeUint256(max) returned error: %v", err)
	}
	for i, b := range maxWord {
		if b != 0xff {
			t.Errorf("encodeUint256(max)[%d] = %02x, want ff", i, b)
		}
	}

	overflow := new(big.Int).Lsh(big.NewInt(1), 256)
	if _, err := encodeUint256(overflow); err == nil {
		t.Error("encodeUint256(2^256) should fail")
	}
	if _, err := encodeUint256(big.NewInt(-1)); err == nil {
		t.Error("encodeUint256(-1) should fail")
	}
	if _, err := encodeUint256(nil); err == nil {
		t.Error("encodeUint256(nil) should fail")
	}
}

func TestEncodeBool(t *testing.T) {
	trueWord := encodeBool(true)
	if !isAllZero(trueWord[:31]) || trueWord[31] != 1 {
		t.Errorf("encodeBool(true) = %x, want trailing 01", trueWord)
	}

	falseWord := encodeBool(false)
	if !isAllZero(falseWord) {
		t.Errorf("encodeBool(false) = %x, want all zero", falseWord)
	}
}

func TestEncodeBytes32(t *testing.T) {
	data := bytes.Repeat([]byte{0xab}, 32)
	word, err := encodeBytes32(data)
	if err != nil {
		t.Fatalf("encodeBytes32 returned error: %v", err)
	}
	if !bytes.Equal(word, data) {
		t.Errorf("encodeBytes32 = %x, want %x", word, data)
	}

	for _, n := range []int{0, 31, 33} {
		if _, err := encodeBytes32(make([]byte, n)); err == nil {
			t.Errorf("encodeBytes32(%d bytes) should fail", n)
		}
	}
}

func TestEncodeString(t *testing.T) {
	cases := []struct {
		value   string
		wantLen int
	}{
		{"", 32},
		{"abc", 64},
		{strings.Repeat("x", 32), 64},
		{strings.Repeat("x", 33), 96},
	}

	for _, c := range cases {
		encoded := encodeString(c.value)
		if len(encoded) != c.wantLen {
			t.Errorf("encodeString(%d bytes) length = %d, want %d", len(c.value), len(encoded), c.wantLen)
			continue
		}

		length, err := decodeUint64Word(encoded[:abiWordSize])
		if err != nil {
			t.Fatalf("decode encoded length: %v", err)
		}
		if length != uint64(len(c.value)) {
			t.Errorf("encoded length = %d, want %d", length, len(c.value))
		}
		if !bytes.Equal(encoded[abiWordSize:abiWordSize+len(c.value)], []byte(c.value)) {
			t.Errorf("encoded payload mismatch for %q", c.value)
		}
		if !isAllZero(encoded[abiWordSize+len(c.value):]) {
			t.Errorf("encoded padding for %q is not zero", c.value)
		}
	}
}

func TestEncodeArgsHeadAndTail(t *testing.T) {
	encoded, err := encodeArgs(staticArg(encodeUint8(7)), dynamicArg(encodeString("hello")))
	if err != nil {
		t.Fatalf("encodeArgs returned error: %v", err)
	}
	// 2 个 head 字 + 1 个 string 尾部（长度字 + 32 字节数据）
	if len(encoded) != 128 {
		t.Fatalf("encoded length = %d, want 128", len(encoded))
	}

	offset, err := decodeUint64Word(encoded[abiWordSize : 2*abiWordSize])
	if err != nil {
		t.Fatalf("decode offset: %v", err)
	}
	if offset != 64 {
		t.Errorf("dynamic offset = %d, want 64", offset)
	}
	value, err := decodeString(encoded, 1)
	if err != nil {
		t.Fatalf("decodeString(encoded, 1) returned error: %v", err)
	}
	if value != "hello" {
		t.Errorf("decoded string = %q, want hello", value)
	}

	// 动态参数在前、静态参数在后：head 依然是 2 个字，尾部位移应从 64 开始。
	mixed, err := encodeArgs(dynamicArg(encodeString("x")), staticArg(encodeUint64(9)))
	if err != nil {
		t.Fatalf("encodeArgs(dynamic, static) returned error: %v", err)
	}
	offset, err = decodeUint64Word(mixed[:abiWordSize])
	if err != nil {
		t.Fatalf("decode offset: %v", err)
	}
	if offset != 64 {
		t.Errorf("dynamic offset = %d, want 64", offset)
	}
	if value, err := decodeString(mixed, 0); err != nil || value != "x" {
		t.Errorf("decodeString(mixed, 0) = %q, %v; want x, nil", value, err)
	}
	if got, err := decodeUint64Word(mixed[abiWordSize : 2*abiWordSize]); err != nil || got != 9 {
		t.Errorf("static word after dynamic = %d, %v; want 9, nil", got, err)
	}

	if _, err := encodeArgs(staticArg([]byte{1, 2, 3})); err == nil {
		t.Error("encodeArgs should reject a static argument that is not 32 bytes")
	}
}

func TestEncodeCall(t *testing.T) {
	sel := keccak256Selector(sigGetUserInfo)
	call, err := encodeCall(sel, encodeUint8(3))
	if err != nil {
		t.Fatalf("encodeCall returned error: %v", err)
	}
	if len(call) != 4+abiWordSize {
		t.Fatalf("call length = %d, want %d", len(call), 4+abiWordSize)
	}
	if !bytes.Equal(call[:4], sel) {
		t.Errorf("call selector = %x, want %x", call[:4], sel)
	}
	if call[len(call)-1] != 3 {
		t.Errorf("call argument = %x, want trailing 03", call[4:])
	}

	if _, err := encodeCall([]byte{1, 2, 3}); err == nil {
		t.Error("encodeCall should reject a selector that is not 4 bytes")
	}
	if _, err := encodeCall(sel, []byte{1}); err == nil {
		t.Error("encodeCall should reject an argument that is not 32 bytes")
	}
}

// ==================== 解码 ====================

func TestDecodeBoolWord(t *testing.T) {
	dirty := make([]byte, abiWordSize)
	dirty[0] = 1

	cases := []struct {
		name    string
		word    []byte
		want    bool
		wantErr bool
	}{
		{"false", make([]byte, abiWordSize), false, false},
		{"true", append(make([]byte, abiWordSize-1), 1), true, false},
		{"two", append(make([]byte, abiWordSize-1), 2), false, true},
		{"dirty high byte", dirty, false, true},
		{"short", make([]byte, abiWordSize-1), false, true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := decodeBoolWord(c.word)
			if (err != nil) != c.wantErr {
				t.Fatalf("decodeBoolWord error = %v, wantErr %v", err, c.wantErr)
			}
			if err == nil && got != c.want {
				t.Errorf("decodeBoolWord = %v, want %v", got, c.want)
			}
		})
	}
}

func TestDecodeUint8Word(t *testing.T) {
	if got, err := decodeUint8Word(encodeUint8(255)); err != nil || got != 255 {
		t.Errorf("decodeUint8Word(255) = %d, %v; want 255, nil", got, err)
	}
	if _, err := decodeUint8Word(encodeUint64(256)); err == nil {
		t.Error("decodeUint8Word(256) should fail instead of truncating")
	}
	if _, err := decodeUint8Word(make([]byte, abiWordSize-1)); err == nil {
		t.Error("decodeUint8Word(short word) should fail")
	}
}

func TestDecodeUint64Word(t *testing.T) {
	maxWord := append(make([]byte, abiWordSize-8), bytes.Repeat([]byte{0xff}, 8)...)
	got, err := decodeUint64Word(maxWord)
	if err != nil || got != ^uint64(0) {
		t.Errorf("decodeUint64Word(max) = %d, %v; want max uint64, nil", got, err)
	}

	overflow := make([]byte, abiWordSize)
	overflow[abiWordSize-9] = 1 // 第 25 字节 → 2^64
	if _, err := decodeUint64Word(overflow); err == nil {
		t.Error("decodeUint64Word(2^64) should fail instead of truncating")
	}
}

func TestDecodeUint256Word(t *testing.T) {
	maxUint256 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	got, err := decodeUint256Word(bytes.Repeat([]byte{0xff}, abiWordSize))
	if err != nil {
		t.Fatalf("decodeUint256Word returned error: %v", err)
	}
	if got.Cmp(maxUint256) != 0 {
		t.Errorf("decodeUint256Word = %s, want %s", got, maxUint256)
	}

	if _, err := decodeUint256Word([]byte{1, 2, 3}); err == nil {
		t.Error("decodeUint256Word(short word) should fail")
	}
}

func TestDecodeAddressWord(t *testing.T) {
	word, err := encodeAddress("0x" + testAddressHex)
	if err != nil {
		t.Fatalf("encodeAddress returned error: %v", err)
	}
	got, err := decodeAddressWord(word)
	if err != nil {
		t.Fatalf("decodeAddressWord returned error: %v", err)
	}
	if got != "0x"+testAddressHex {
		t.Errorf("decodeAddressWord = %s, want 0x%s", got, testAddressHex)
	}

	dirty := make([]byte, abiWordSize)
	dirty[0] = 1
	if _, err := decodeAddressWord(dirty); err == nil {
		t.Error("decodeAddressWord should reject a non-zero high byte")
	}
	if _, err := decodeAddressWord(word[:abiWordSize-1]); err == nil {
		t.Error("decodeAddressWord should reject a short word")
	}
}

func TestDecodeBytes32Word(t *testing.T) {
	word := bytes.Repeat([]byte{0xcd}, abiWordSize)
	got, err := decodeBytes32Word(word)
	if err != nil {
		t.Fatalf("decodeBytes32Word returned error: %v", err)
	}
	if !bytes.Equal(got, word) {
		t.Errorf("decodeBytes32Word = %x, want %x", got, word)
	}

	word[0] = 0x00 // 返回值是副本，不应随输入变化
	if got[0] != 0xcd {
		t.Error("decodeBytes32Word should return a copy, not an alias")
	}
	if _, err := decodeBytes32Word(word[:abiWordSize-1]); err == nil {
		t.Error("decodeBytes32Word should reject a short word")
	}
}

func TestDecodeStaticTuple(t *testing.T) {
	data := concatWords(encodeUint8(2), encodeUint8(2), encodeBool(true))

	words, err := decodeStaticTuple(data, 3)
	if err != nil {
		t.Fatalf("decodeStaticTuple returned error: %v", err)
	}
	if len(words) != 3 {
		t.Fatalf("words length = %d, want 3", len(words))
	}
	if role, err := decodeUint8Word(words[0]); err != nil || role != 2 {
		t.Errorf("role = %d, %v; want 2, nil", role, err)
	}
	if active, err := decodeBoolWord(words[2]); err != nil || !active {
		t.Errorf("active = %v, %v; want true, nil", active, err)
	}

	if _, err := decodeStaticTuple(data[:len(data)-1], 3); err == nil {
		t.Error("decodeStaticTuple should fail when the payload is one byte short")
	}
	if _, err := decodeStaticTuple(data, 0); err == nil {
		t.Error("decodeStaticTuple with arity 0 should fail")
	}
}

func TestDecodeString(t *testing.T) {
	valid, err := encodeArgs(dynamicArg(encodeString("hello")))
	if err != nil {
		t.Fatalf("encodeArgs returned error: %v", err)
	}
	got, err := decodeString(valid, 0)
	if err != nil {
		t.Fatalf("decodeString returned error: %v", err)
	}
	if got != "hello" {
		t.Errorf("decodeString = %q, want hello", got)
	}

	empty, err := encodeArgs(dynamicArg(encodeString("")))
	if err != nil {
		t.Fatalf("encodeArgs(empty string) returned error: %v", err)
	}
	if got, err := decodeString(empty, 0); err != nil || got != "" {
		t.Errorf("decodeString(empty) = %q, %v; want \"\", nil", got, err)
	}

	cases := []struct {
		name string
		data []byte
	}{
		{"empty payload", nil},
		{"head index out of bounds", concatWords(encodeUint64(32))},
		{"misaligned offset", concatWords(encodeUint64(33))},
		{"offset outside payload", concatWords(encodeUint64(64), encodeUint64(0))},
		{
			"length exceeds payload",
			append(concatWords(encodeUint64(32), encodeUint64(100)), []byte("hello")...),
		},
		{
			"missing padding",
			append(concatWords(encodeUint64(32), encodeUint64(5)), []byte("hello")...),
		},
		{
			"non-zero padding",
			append(concatWords(encodeUint64(32), encodeUint64(1)), 0xff, 0, 0, 0, 0, 0, 0, 0,
				0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0),
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := decodeString(c.data, 0); err == nil {
				t.Errorf("decodeString(%s) should fail", c.name)
			}
		})
	}
}

func TestDecodeStringArray(t *testing.T) {
	values := []string{"RULE_ADS_001", "RULE_INVEST_001", ""}
	encoded := buildStringArray(t, values)

	got, err := decodeStringArray(encoded)
	if err != nil {
		t.Fatalf("decodeStringArray returned error: %v", err)
	}
	if len(got) != len(values) {
		t.Fatalf("decoded %d values, want %d", len(got), len(values))
	}
	for i := range values {
		if got[i] != values[i] {
			t.Errorf("value[%d] = %q, want %q", i, got[i], values[i])
		}
	}

	empty := buildStringArray(t, nil)
	got, err = decodeStringArray(empty)
	if err != nil {
		t.Fatalf("decodeStringArray(empty) returned error: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Errorf("decodeStringArray(empty) = %#v, want non-nil empty slice", got)
	}

	malformed := []struct {
		name string
		data []byte
	}{
		{"empty payload", nil},
		{"length exceeds capacity", concatWords(encodeUint64(32), encodeUint64(1<<40))},
		{"misaligned element offset", concatWords(encodeUint64(32), encodeUint64(1), encodeUint64(1))},
		{"element offset outside payload", concatWords(encodeUint64(32), encodeUint64(1), encodeUint64(32))},
		{
			"element offset near uint64 max",
			concatWords(encodeUint64(32), encodeUint64(1), encodeUint64(^uint64(0)-31)),
		},
	}

	for _, c := range malformed {
		t.Run(c.name, func(t *testing.T) {
			if _, err := decodeStringArray(c.data); err == nil {
				t.Errorf("decodeStringArray(%s) should fail", c.name)
			}
		})
	}
}

// TestDecodersDoNotPanicOnTruncatedInput 对合法返回值的每个前缀调用解码器：
// 任何截断都必须返回 error，而不是 panic（panic 会让服务进程直接退出）。
func TestDecodersDoNotPanicOnTruncatedInput(t *testing.T) {
	full, err := encodeArgs(staticArg(encodeBool(true)), dynamicArg(encodeString("reason")))
	if err != nil {
		t.Fatalf("encodeArgs returned error: %v", err)
	}
	array := buildStringArray(t, []string{"RULE_A", "RULE_B"})

	for cut := 0; cut <= len(full); cut++ {
		part := full[:cut]
		_, _ = decodeBoolWord(part)
		_, _ = decodeStaticTuple(part, 2)
		_, _ = decodeString(part, 1)
		_, _ = decodeStringArray(part)
	}
	for cut := 0; cut <= len(array); cut++ {
		_, _ = decodeStringArray(array[:cut])
	}
}

// ==================== 测试辅助 ====================

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func concatWords(words ...[]byte) []byte {
	out := make([]byte, 0, len(words)*abiWordSize)
	for _, word := range words {
		out = append(out, word...)
	}
	return out
}

// buildStringArray 按 ABI 规范构造 string[] 返回值：
// head 偏移 → [长度][元素偏移...][元素数据...]，元素偏移相对于长度字之后的起点。
func buildStringArray(t *testing.T, values []string) []byte {
	t.Helper()

	body := encodeUint64(uint64(len(values)))
	var elemHeads, elemBodies []byte
	for _, value := range values {
		elemHeads = append(elemHeads, encodeUint64(uint64(len(values)*abiWordSize+len(elemBodies)))...)
		elemBodies = append(elemBodies, encodeString(value)...)
	}
	body = append(body, elemHeads...)
	body = append(body, elemBodies...)

	encoded, err := encodeArgs(dynamicArg(body))
	if err != nil {
		t.Fatalf("encode string array: %v", err)
	}
	return encoded
}
