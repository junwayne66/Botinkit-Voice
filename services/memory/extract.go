package memory

import (
	"regexp"
	"strings"
)

// This deliberately narrow offline extractor accepts explicit, attributable
// decisions. It does not guess preferences from questions or casual mentions.
type candidate struct {
	kind, key, value, evidence string
}

var (
	order       = regexp.MustCompile(`^以后(?:我的)?(?:所有)?报告(?:都)?(先(?:列|写|说|看)(?:结论|风险|要点|摘要|建议))$`)
	preference  = regexp.MustCompile(`^(?:以后)?我(?:喜欢|偏好)([\p{Han}a-zA-Z]{1,32})$`)
	alias       = regexp.MustCompile(`^项目\s*([A-Za-z0-9\p{Han}]{1,24}?)\s*(?:的代号定为|代号是|叫|定名为)([\p{Han}A-Za-z0-9]{1,24})(?:，组内简称([\p{Han}A-Za-z0-9]{1,12}))?$`)
	decision    = regexp.MustCompile(`^(?:我|我们|这次评审)决定(?:用|采用)([\p{Han}A-Za-z0-9]{1,32})作([\p{Han}A-Za-z0-9]{1,24})$`)
	sensitive   = regexp.MustCompile(`(?i)(密码|口令|密钥|地址|身份证|病历|账号|卡号|验证码|token|secret|password|https?://|@|[0-9]{7})`)
	restriction = regexp.MustCompile(`^([\p{Han}A-Za-z]{1,24})只供([\p{Han}]{1,16})使用，(?:不要|禁止|不得)([\p{Han}]{1,24})$`)
	tentative   = regexp.MustCompile(`(可能|也许|暂时|听说|猜|建议我|他说|她说|要不|如果|是否|是不是|[？?]|有人说)`)
)

func extract(raw string) []candidate {
	if sensitive.MatchString(raw) || tentative.MatchString(raw) {
		return nil
	}
	var out []candidate
	clauses := strings.FieldsFunc(raw, func(r rune) bool { return strings.ContainsRune("。；;！!\n", r) })
	for _, clause := range clauses {
		c := strings.TrimSpace(clause)
		if c == "" {
			continue
		}
		if m := order.FindStringSubmatch(c); m != nil {
			out = append(out, candidate{"preference", "报告.顺序", m[1], c})
		} else if m := alias.FindStringSubmatch(c); m != nil {
			value := m[2]
			if m[3] != "" {
				value += "，组内简称" + m[3]
			}
			out = append(out, candidate{"decision", "项目" + m[1] + ".别名", value, c})
		} else if m := decision.FindStringSubmatch(c); m != nil {
			out = append(out, candidate{"decision", m[2], m[1], c})
		} else if m := preference.FindStringSubmatch(c); m != nil {
			out = append(out, candidate{"preference", "偏好." + m[1], m[1], c})
		} else if m := restriction.FindStringSubmatch(c); m != nil {
			out = append(out, candidate{"decision", m[1] + ".范围", c, c})
		}
	}
	return out
}
