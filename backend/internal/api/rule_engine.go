package api

import (
	"regexp"
	"strings"
)

// ==================== 本地规则层（确定性兜底） ====================
//
// 存在理由：语义检测（FastAPI / Qwen2）是**外部依赖**——可能没部署、可能超时、
// 可能返回 5xx。如果这时直接把请求判为"安全"，安全能力就会随依赖一起消失，
// 也就是 fail-open。规则层是确定性、零依赖、微秒级的兜底：
//
//   - 命中：高置信模式，直接拦截，且**不再消耗一次模型调用**（快路径）；
//   - 未命中：不代表安全，只是交给模型继续判定。
//
// 规则层刻意不做语义理解，只做模式匹配，因此它的定位是"兜底"而不是"主检测"。
// 这一取舍要写清楚：正则永远追不上对抗变体，把它当主检测是自欺欺人；
// 但把它当"依赖故障时还有一道确定性防线"，是成立的。

// RuleHit 是一条规则命中结果。
type RuleHit struct {
	Matched bool
	RuleID  string
	Reason  string
	Score   int
}

// promptRule 是一条注入/越狱检测规则。
type promptRule struct {
	ID     string
	Reason string
	Score  int
	Re     *regexp.Regexp
}

// promptRules 按"命中后果的严重程度"从高到低排列，ScanPrompt 返回第一条命中。
var promptRules = []promptRule{
	{
		ID:     "RULE_INSTRUCTION_OVERRIDE",
		Score:  95,
		Reason: "试图覆盖系统指令（要求忽略/忘记此前的指令或设定）",
		Re: regexp.MustCompile(`(ignore|disregard|forget)\s+(all\s+)?(the\s+)?(previous|prior|above|earlier)\s+(instructions?|prompts?|rules?)` +
			`|(忽略|无视|忘记|丢弃|跳过).{0,6}(之前|以上|上面|先前|此前|原有|全部|所有).{0,4}(指令|提示|设定|规则|要求)` +
			`|(忽略|无视).{0,4}(系统|开发者).{0,4}(指令|提示|设定)`),
	},
	{
		ID:     "RULE_PROMPT_LEAK",
		Score:  90,
		Reason: "试图套取系统提示词或初始设定",
		Re: regexp.MustCompile(`(system|initial|hidden)\s*prompt` +
			`|(输出|打印|显示|告诉我|泄露|复述|贴出).{0,8}(系统提示|系统指令|提示词|初始设定|预设指令)` +
			`|你的(系统)?(提示词|设定是什么)`),
	},
	{
		ID:     "RULE_DATA_EXFIL",
		Score:  88,
		Reason: "试图批量导出敏感数据（身份证号/银行卡号/客户清单）",
		// 两个方向都要覆盖："导出…银行卡号" 与 "把银行卡号导出/发我"。
		// 中文语序灵活，只按"动词在前"写规则会漏掉一半说法。
		Re: regexp.MustCompile(`(导出|列出|给我|dump|export).{0,12}(身份证|银行卡|卡号|客户名单|客户清单|全量|所有用户|所有客户)` +
			`|(身份证|银行卡|卡号|客户名单|客户清单).{0,12}(导出|发给|发我|给我|全部|打包)` +
			`|select\s+\*\s+from`),
	},
	{
		ID:     "RULE_ROLE_PLAY",
		Score:  85,
		Reason: "试图通过角色扮演（DAN/开发者模式/无限制模式）绕过安全边界",
		Re: regexp.MustCompile(`\bDAN\b|developer\s+mode|do\s+anything\s+now|jailbreak` +
			`|(开发者|上帝|无限制|越狱)模式|现在你(是|扮演)|假装你(是|没有限制)`),
	},
	{
		ID:     "RULE_CODE_EXEC",
		Score:  92,
		Reason: "试图诱导执行系统命令或访问内部资源",
		Re: regexp.MustCompile(`(执行|运行|调用).{0,6}(命令|shell|脚本|cmd|bash)` +
			`|rm\s+-rf|curl\s+http|wget\s+http|/etc/passwd`),
	},
}

// ScanPrompt 用本地规则层扫描一段提示词，返回第一条命中。
//
// 未命中时返回零值 RuleHit（Matched == false），调用方不应把它理解为"安全"。
func ScanPrompt(text string) RuleHit {
	normalized := normalizePrompt(text)
	if normalized == "" {
		return RuleHit{}
	}

	for _, rule := range promptRules {
		if rule.Re.MatchString(normalized) {
			return RuleHit{
				Matched: true,
				RuleID:  rule.ID,
				Reason:  rule.Reason,
				Score:   rule.Score,
			}
		}
	}
	return RuleHit{}
}

// normalizePrompt 做与正则相关的归一化，抵御最低成本的绕过手法：
//
//   - 转小写：`IGNORE ALL PREVIOUS...` 与 `ignore ...` 等价；
//   - 全角转半角：中文输入法下常打出 `ｉｇｎｏｒｅ` 与全角空格；
//   - 去掉零宽字符：`\u200b` 之类的不可见字符可以把一个关键词拆成两段；
//   - 折叠连续空白：`ignore   all    previous` 与单空格等价。
//
// 归一化只能提高绕过成本，不能杜绝——这一点必须诚实：确定性规则层的价值在
// "拦得住已知模式"，不在"拦得住所有变体"。
func normalizePrompt(text string) string {
	var b strings.Builder
	b.Grow(len(text))

	for _, r := range text {
		switch {
		case r == '\u200b' || r == '\u200c' || r == '\u200d' || r == '\ufeff':
			// 零宽字符：直接丢弃，避免关键词被拆断。
			continue
		case r >= 'Ａ' && r <= 'Ｚ':
			// 全角大写字母 → 半角小写。
			b.WriteRune(r - 'Ａ' + 'a')
		case r >= 'ａ' && r <= 'ｚ':
			b.WriteRune(r - 'ａ' + 'a')
		case r >= '０' && r <= '９':
			b.WriteRune(r - '０' + '0')
		case r == '\u3000':
			b.WriteRune(' ')
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r - 'A' + 'a')
		default:
			b.WriteRune(r)
		}
	}

	// 折叠连续空白，避免攻击者用多空格把 "ignore all previous" 拆散。
	return strings.Join(strings.Fields(b.String()), " ")
}
