package contract

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"

	"golang.org/x/crypto/sha3"
)

// abiWordSize 是 EVM ABI 中一个定长槽位的字节数。
const abiWordSize = 32

// keccak256Selector 返回函数签名的 4 字节选择子（Solidity ABI 的函数标识）。
//
// 必须使用 LegacyKeccak256：以太坊/联盟链用的是原始 Keccak-256，而非 FIPS-202
// 的 SHA3-256。两者仅在 padding 上不同，结果不可互换，用错会得到完全不同的选择子。
func keccak256Selector(sig string) []byte {
	sum := keccak256([]byte(sig))
	return sum[:4]
}

// keccak256 计算 Keccak-256 摘要（32 字节）。
func keccak256(data []byte) []byte {
	hasher := sha3.NewLegacyKeccak256()
	_, _ = hasher.Write(data)
	return hasher.Sum(nil)
}

// ==================== 编码 ====================

// encodeAddress 把 0x 前缀可选的 20 字节十六进制地址编码为一个 32 字节字
// （高 12 字节补零）。
func encodeAddress(addr string) ([]byte, error) {
	raw := strings.TrimSpace(addr)
	if strings.HasPrefix(raw, "0x") || strings.HasPrefix(raw, "0X") {
		raw = raw[2:]
	}
	if len(raw) != 40 {
		return nil, fmt.Errorf("abi: address must be 40 hex characters (20 bytes), got %d", len(raw))
	}
	decoded, err := hex.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("abi: address is not valid hex: %w", err)
	}

	word := make([]byte, abiWordSize)
	copy(word[abiWordSize-len(decoded):], decoded)
	return word, nil
}

// encodeUint8 把 uint8 编码为 32 字节字（左补零）。
// Solidity 的 enum 在 ABI 中的规范类型就是 uint8。
func encodeUint8(v uint8) []byte {
	word := make([]byte, abiWordSize)
	word[abiWordSize-1] = v
	return word
}

// encodeUint64 把 uint64 编码为 32 字节字（左补零）。
func encodeUint64(v uint64) []byte {
	word := make([]byte, abiWordSize)
	binary.BigEndian.PutUint64(word[abiWordSize-8:], v)
	return word
}

// encodeUint256 把非负 big.Int 编码为 32 字节字。超出 256 位返回 error。
func encodeUint256(v *big.Int) ([]byte, error) {
	if v == nil {
		return nil, fmt.Errorf("abi: uint256 value is nil")
	}
	if v.Sign() < 0 {
		return nil, fmt.Errorf("abi: uint256 value is negative: %s", v)
	}
	if v.BitLen() > 256 {
		return nil, fmt.Errorf("abi: uint256 value overflows 256 bits: %s", v)
	}
	word := make([]byte, abiWordSize)
	v.FillBytes(word)
	return word, nil
}

// encodeBool 把 bool 编码为 32 字节字（0 或 1）。
func encodeBool(v bool) []byte {
	word := make([]byte, abiWordSize)
	if v {
		word[abiWordSize-1] = 1
	}
	return word
}

// encodeBytes32 把恰好 32 字节的数据编码为一个 ABI 字。
func encodeBytes32(b []byte) ([]byte, error) {
	if len(b) != abiWordSize {
		return nil, fmt.Errorf("abi: bytes32 must be exactly %d bytes, got %d", abiWordSize, len(b))
	}
	word := make([]byte, abiWordSize)
	copy(word, b)
	return word, nil
}

// encodeString 把 string 编码成 ABI 的“尾部”形式：长度字 + 数据 + 零填充到 32 字节对齐。
//
// 注意它不含指向尾部的偏移量；偏移量由 encodeArgs 在拼接参数时写入 head。
func encodeString(s string) []byte {
	padded := padToWord(len(s))
	out := make([]byte, abiWordSize+padded)
	binary.BigEndian.PutUint64(out[abiWordSize-8:], uint64(len(s)))
	copy(out[abiWordSize:], s)
	return out
}

// abiArg 是 encodeArgs 的一个参数：静态参数的 payload 必须恰好 32 字节；
// 动态参数的 payload 是它的尾部编码（例如 encodeString 的输出）。
type abiArg struct {
	payload []byte
	dynamic bool
}

// staticArg 构造一个静态参数（address / uint / bool / bytes32）。
func staticArg(payload []byte) abiArg {
	return abiArg{payload: payload}
}

// dynamicArg 构造一个动态参数（string / bytes / 数组）。
func dynamicArg(payload []byte) abiArg {
	return abiArg{payload: payload, dynamic: true}
}

// encodeArgs 按 ABI 规范拼接一组参数：先放所有 head 槽位，再依次放动态参数的尾部。
// 动态参数在 head 中写的是“从参数区起点算起”的字节偏移量。
func encodeArgs(args ...abiArg) ([]byte, error) {
	headSize := abiWordSize * len(args)
	head := make([]byte, 0, headSize)
	var tail []byte

	for i, arg := range args {
		if arg.dynamic {
			offset, err := encodeUint256(new(big.Int).SetUint64(uint64(headSize + len(tail))))
			if err != nil {
				return nil, fmt.Errorf("abi: encode argument %d offset: %w", i, err)
			}
			head = append(head, offset...)
			tail = append(tail, arg.payload...)
			continue
		}
		if len(arg.payload) != abiWordSize {
			return nil, fmt.Errorf("abi: static argument %d must be %d bytes, got %d",
				i, abiWordSize, len(arg.payload))
		}
		head = append(head, arg.payload...)
	}

	return append(head, tail...), nil
}

// encodeCall 拼接 selector 与一组静态参数，得到 eth_call 的 data。
//
// 本项目现有只读合约方法（checkAccess / getUserInfo / currentVersionId /
// versions / getActiveRuleIds）的参数全是静态类型，因此这里不处理动态参数；
// 需要动态参数时用 encodeArgs。
func encodeCall(selector []byte, args ...[]byte) ([]byte, error) {
	if len(selector) != 4 {
		return nil, fmt.Errorf("abi: selector must be 4 bytes, got %d", len(selector))
	}
	out := make([]byte, 0, len(selector)+abiWordSize*len(args))
	out = append(out, selector...)
	for i, arg := range args {
		if len(arg) != abiWordSize {
			return nil, fmt.Errorf("abi: call argument %d must be %d bytes, got %d",
				i, abiWordSize, len(arg))
		}
		out = append(out, arg...)
	}
	return out, nil
}

// ==================== 解码 ====================

// abiWord 返回 data 中第 index 个 32 字节字。越界返回 error（不 panic）。
func abiWord(data []byte, index int) ([]byte, error) {
	if index < 0 {
		return nil, fmt.Errorf("abi: negative word index %d", index)
	}
	if index >= len(data)/abiWordSize {
		return nil, fmt.Errorf("abi: word %d is out of bounds for %d-byte payload", index, len(data))
	}
	start := index * abiWordSize
	return data[start : start+abiWordSize], nil
}

// decodeStaticTuple 把返回值切成 n 个静态字。
//
// 它只做边界切分，不理解每个字的具体类型；调用方随后用 decodeXxxWord 解释每个字。
// 静态返回值元组（如 getUserInfo 的 (uint8,uint8,bool)）就靠它取出各字段。
func decodeStaticTuple(data []byte, n int) ([][]byte, error) {
	if n <= 0 {
		return nil, fmt.Errorf("abi: tuple arity must be positive, got %d", n)
	}
	if n > len(data)/abiWordSize {
		return nil, fmt.Errorf("abi: want %d words but payload is only %d bytes", n, len(data))
	}

	words := make([][]byte, n)
	for i := 0; i < n; i++ {
		words[i] = data[i*abiWordSize : (i+1)*abiWordSize]
	}
	return words, nil
}

// requireWord 校验传入的切片确实是一个 32 字节字。
func requireWord(word []byte) error {
	if len(word) != abiWordSize {
		return fmt.Errorf("abi: word must be %d bytes, got %d", abiWordSize, len(word))
	}
	return nil
}

// decodeBoolWord 解析 bool 字。严格只接受 0/1，其余值视为畸形返回。
func decodeBoolWord(word []byte) (bool, error) {
	if err := requireWord(word); err != nil {
		return false, err
	}
	for i := 0; i < abiWordSize-1; i++ {
		if word[i] != 0 {
			return false, fmt.Errorf("abi: invalid bool word: high bytes are not zero")
		}
	}
	switch word[abiWordSize-1] {
	case 0:
		return false, nil
	case 1:
		return true, nil
	default:
		return false, fmt.Errorf("abi: invalid bool value %d (want 0 or 1)", word[abiWordSize-1])
	}
}

// decodeUint8Word 解析 uint8 字。高 31 字节必须为零，否则说明返回值超出 uint8（不静默截断）。
func decodeUint8Word(word []byte) (uint8, error) {
	if err := requireWord(word); err != nil {
		return 0, err
	}
	for i := 0; i < abiWordSize-1; i++ {
		if word[i] != 0 {
			return 0, fmt.Errorf("abi: uint8 value overflows 8 bits: %x", word)
		}
	}
	return word[abiWordSize-1], nil
}

// decodeUint64Word 解析 uint64 字。高 24 字节必须为零，否则返回溢出错误。
func decodeUint64Word(word []byte) (uint64, error) {
	if err := requireWord(word); err != nil {
		return 0, err
	}
	for i := 0; i < abiWordSize-8; i++ {
		if word[i] != 0 {
			return 0, fmt.Errorf("abi: uint64 value overflows 64 bits: %x", word)
		}
	}
	return binary.BigEndian.Uint64(word[abiWordSize-8:]), nil
}

// decodeUint256Word 解析 uint256 字。
func decodeUint256Word(word []byte) (*big.Int, error) {
	if err := requireWord(word); err != nil {
		return nil, err
	}
	return new(big.Int).SetBytes(word), nil
}

// decodeAddressWord 解析 address 字（高 12 字节必须为零），返回 0x 前缀的小写地址。
func decodeAddressWord(word []byte) (string, error) {
	if err := requireWord(word); err != nil {
		return "", err
	}
	for i := 0; i < abiWordSize-20; i++ {
		if word[i] != 0 {
			return "", fmt.Errorf("abi: invalid address word: high bytes are not zero")
		}
	}
	return "0x" + hex.EncodeToString(word[abiWordSize-20:]), nil
}

// decodeBytes32Word 解析 bytes32 字，返回其副本。
func decodeBytes32Word(word []byte) ([]byte, error) {
	if err := requireWord(word); err != nil {
		return nil, err
	}
	out := make([]byte, abiWordSize)
	copy(out, word)
	return out, nil
}

// decodeOffsetWord 读取第 index 个字并把其中的正整数偏移量转换为 uint64。
func decodeOffsetWord(data []byte, index int) (uint64, error) {
	word, err := abiWord(data, index)
	if err != nil {
		return 0, err
	}
	return decodeUint64Word(word)
}

// decodeString 解析动态 string：head 的第 headIndex 个字是偏移量，
// 偏移处依次是长度字和数据（32 字节对齐、零填充）。
func decodeString(data []byte, headIndex int) (string, error) {
	offset, err := decodeOffsetWord(data, headIndex)
	if err != nil {
		return "", err
	}
	return decodeStringBody(data, offset)
}

// decodeStringBody 从 data 的 offset 位置（长度字）解析一个 string。
func decodeStringBody(data []byte, offset uint64) (string, error) {
	if offset%abiWordSize != 0 {
		return "", fmt.Errorf("abi: string offset %d is not %d-byte aligned", offset, abiWordSize)
	}

	dataLen := uint64(len(data))
	if offset > dataLen || dataLen-offset < abiWordSize {
		return "", fmt.Errorf("abi: string offset %d is outside %d-byte payload", offset, dataLen)
	}

	length, err := decodeUint64Word(data[offset : offset+abiWordSize])
	if err != nil {
		return "", fmt.Errorf("abi: decode string length: %w", err)
	}

	start := offset + abiWordSize
	if length > dataLen-start {
		return "", fmt.Errorf("abi: string length %d exceeds the %d remaining bytes", length, dataLen-start)
	}

	// 长度之后必须补齐到 32 字节边界；数据区之外不要求存在，缺 padding 视为畸形。
	paddedLength := padToWord64(length)
	if paddedLength > dataLen-start {
		return "", fmt.Errorf("abi: string is missing %d bytes of padding", paddedLength-(dataLen-start))
	}

	end := start + length
	for _, b := range data[end : start+paddedLength] {
		if b != 0 {
			return "", fmt.Errorf("abi: string padding is not zero")
		}
	}

	return string(data[start:end]), nil
}

// decodeStringArray 解析 string[] 返回值。
//
// 布局：head 偏移 → [数组长度][元素1偏移][元素2偏移]...[元素1数据][元素2数据]...
// 元素偏移是相对于“数组长度字之后”的起点计算的。
func decodeStringArray(data []byte) ([]string, error) {
	arrayOffset, err := decodeOffsetWord(data, 0)
	if err != nil {
		return nil, err
	}
	if arrayOffset%abiWordSize != 0 {
		return nil, fmt.Errorf("abi: array offset %d is not %d-byte aligned", arrayOffset, abiWordSize)
	}

	dataLen := uint64(len(data))
	if arrayOffset > dataLen || dataLen-arrayOffset < abiWordSize {
		return nil, fmt.Errorf("abi: array offset %d is outside %d-byte payload", arrayOffset, dataLen)
	}

	length, err := decodeUint64Word(data[arrayOffset : arrayOffset+abiWordSize])
	if err != nil {
		return nil, fmt.Errorf("abi: decode array length: %w", err)
	}

	base := arrayOffset + abiWordSize
	remaining := dataLen - base
	// 每个元素至少需要一个偏移字；先按这个下界校验，避免按恶意 length 分配巨量内存。
	if length > remaining/abiWordSize {
		return nil, fmt.Errorf("abi: array length %d exceeds payload capacity %d",
			length, remaining/abiWordSize)
	}

	values := make([]string, 0, int(length))
	for i := uint64(0); i < length; i++ {
		elemOffset, err := decodeOffsetWord(data, int(base/abiWordSize+i))
		if err != nil {
			return nil, fmt.Errorf("abi: decode array element %d offset: %w", i, err)
		}
		if elemOffset%abiWordSize != 0 {
			return nil, fmt.Errorf("abi: array element %d offset %d is not %d-byte aligned",
				i, elemOffset, abiWordSize)
		}
		// 先比较偏移与剩余长度再相加，避免 elemOffset 接近 uint64 上限时回绕。
		if elemOffset > dataLen-base {
			return nil, fmt.Errorf("abi: array element %d offset %d is outside payload", i, elemOffset)
		}
		elemStart := base + elemOffset

		value, err := decodeStringBody(data, elemStart)
		if err != nil {
			return nil, fmt.Errorf("abi: decode array element %d: %w", i, err)
		}
		values = append(values, value)
	}

	return values, nil
}

// padToWord 返回 n 向上取整到 32 字节边界的长度（int 版本，供编码使用）。
func padToWord(n int) int {
	return (n + abiWordSize - 1) / abiWordSize * abiWordSize
}

// padToWord64 返回 n 向上取整到 32 字节边界的长度（uint64 版本，供解码使用）。
func padToWord64(n uint64) uint64 {
	return (n + abiWordSize - 1) / abiWordSize * abiWordSize
}
