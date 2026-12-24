package intent

import (
	"regexp"
	"strings"
	"unicode"
)

// Floor describes speech permission for the negotiated Mac profile only.
// Even an explicit invitation cannot authorize an operation or a memory write.
type Floor string

const (
	Infer        Floor = ""
	Ignore       Floor = "ignore"
	Answer       Floor = "answer"
	Listen       Floor = "listen"
	Strict       Floor = "strict"
	Invite       Floor = "invite"
	Resume       Floor = "resume"
	Join         Floor = "join"
	StopSpeaking Floor = "stop"
	Contribute   Floor = "contribute"
	ForgetNotes  Floor = "forget"
)

var otherTarget = regexp.MustCompile("^(?:[小老阿][一-龥]|同学们|各位|大家|朋友们|爸爸|妈妈|同事们|[一-龥]{1,3}哥|[一-龥]{1,3}姐)(?:你|咱|请|听|帮|说|来|快|觉得|能|要)")
var directName = regexp.MustCompile("^(?:你好|嗨|嘿)?(?:小婷|语音助手|小助手|助手|智能助手|botinkit|ai助手|ai\\b)")
var askByName = regexp.MustCompile("^你?(?:觉得|认为)(?:呢|怎么样|如何)$")
var ownName = regexp.MustCompile("^(?:请问)?(?:(?:你(?:还)?(?:知道|记得|认得))?(?:我叫(?:什么|啥)(?:名字|名)?|我的(?:名字|称呼)是什么|我是谁)|你(?:还)?(?:知道|记得|认得)我的(?:名字|称呼))(?:吗|嘛|呀|啊|呢)?$")

const quotedSpeech = "“”‘’「」『』\"'《》"

// Only a direct, standalone question about the current speaker can request
// local readback. Never let a predicted intent or a quotation opt into it.
func DeskOwnName(text string) bool {
	if strings.ContainsAny(text, quotedSpeech) {
		return false
	}
	value := directName.ReplaceAllString(deskText(text), "")
	return ownName.MatchString(value)
}

var nameReport = regexp.MustCompile("^(?:(?:你好|嗨|嘿)[，,]?)?小婷(?:刚才|之前|曾经|也)?(?:说|问|觉得|认为|提到|的意思|建议|回答|告诉|讲)")
var explicitQuestion = regexp.MustCompile("^(?:你|您|请你|请您|能不能|请|麻烦你|可以)?(?:怎么看|怎么想|有什么(?:意见|看法|建议|想法)|说呢|觉得呢|说说(?:你的)?(?:看法|意见|建议)|综合|总结|概括|归纳|分析一下|发表|给(?:我|我们|大家)?(?:一个|点|些)?(?:建议|意见)|(?:来)?(?:说|讲)两句|来讲讲|来回答|来点评|回答一下|回答吧|来总结|能总结|来评价)")
var restriction = regexp.MustCompile("(?:先听(?:着|一下|我|大家|咱|这|小组|听我们|完|等|别|不要|不说|$)|先旁听|请旁听|你旁听|听我们(?:说|聊|谈|商量|讨论)|听我(?:说|讲)完|只听(?:着|我|大家|不|别|$)|安静听|先(?:不要|别)(?:说(?:了|话|$)|回答|发言|插话)|(?:^|你|请|现在)不要回答|不要(?:插话|给建议|发言)|别插话|等我(?:叫|邀请|问|说完|讲完)|暂时不(?:用|要)(?:说|回答|发言)|不用回复|暂时别说|不要打断)")
var quoted = regexp.MustCompile("(?:他说|她说|他问|她问|同事问|我听到|有人在问|转述|原话|电视里|视频里|录音里|他们说|他们问|让你先听|引用)")
var conditional = regexp.MustCompile("(?:举例|比如说|假如|如果|这句话|刚才说的)")
var holdRelease = regexp.MustCompile("(?:我说.*(?:对话前|说话前|回答前)|等.*(?:恢复|解除|结束旁听)|除非.*(?:叫你|恢复)|任何问题都先别答)")
var directAdvice = regexp.MustCompile("(?:你怎么看|你怎么想|你有什么(?:看法|建议|意见)|你觉得呢|你来总结)(?:呢|吧|答完继续听)?$")
var discussionStart = regexp.MustCompile("(?:旁听|听我们|听大家|听小组|听一听我们|大家讨论|我们讨论|商量|开会|会议|先听.*(?:意见|方案|讨论))")
var assistantName = regexp.MustCompile(`^[嗯呃啊]?(?:你好|嗨|嘿|请|麻烦)?小婷`)

const listenCommand = `(?:请你?|你)?(?:现在)?(?:开始|进入)旁听(?:模式)?(?:吧|一下)?(?:先?(?:不要说话|别说话|等我问你再说))?$`

var startListening = regexp.MustCompile("^" + listenCommand)

// A garbled or missing vocative can request silence. It is never evidence
// of consent, even if it sounds similar to the assistant's name.
const nameSound = `[小校孝晓][亭庭停婷]`

var transcribedName = regexp.MustCompile("^" + nameSound)
var quietStart = regexp.MustCompile(`^[嗯呃啊]?(?:小[一-龥]|夏天|暂停|` + nameSound + `)?` + listenCommand + `|^(?:开始|进入)旁听不需要我回答$`)
var askSummary = regexp.MustCompile(`^(?:请你?|你|麻烦你?)?(?:能不能|能|可以)?(?:帮|给|替)(?:我们|我|大家)(?:总结|概括|归纳|综合|分析)`)
var endListening = regexp.MustCompile(`^(?:请你?|你)?(?:现在)?(?:(?:结束|退出|取消)旁听(?:模式)?|恢复(?:正常)?(?:对话|聊天|交流|回答)|解除(?:只听|静默)|(?:不用|不要|别)(?:只听|旁听)|加入(?:我们的?)?讨论|(?:接下来|现在)(?:咱们|我们)?一起(?:讨论|聊|规划))(?:吧|了)?`)

// An addressed change of subject can settle the floor before the new
// subject is complete. “我们换” alone can still be a side conversation.
var redirect = regexp.MustCompile("^(?:换成|改成讲|(?:请(?:你)?|你能(?:不能)?|能不能|麻烦你)(?:换成|改成|改为|换一?个)|(?:我们|咱们)?换一?个话题)")

var changeOfMind = regexp.MustCompile("^(?:更正|纠正|我改|改为|改成|不对|时间改|我说错|应该是|不是.+改)")
var forgetRecord = regexp.MustCompile("^不要保存(?:(?:这次|本次|我们的|刚才的)?(?:讨论|对话|记录|会议|通话|聊天)|$)")
var notNow = regexp.MustCompile("(?:请)?(?:算了|先别回答|不要回答|别回答|不用答|不必回复|不问你|没问你|没有问你|不是问你|待会儿再|等会再|一会儿再|稍后再|到时候再|之后再|先不用说|先别总结|先别说)")
var keepTalking = regexp.MustCompile("(?:恢复(?:正常)?(?:对话|交流|回答|聊天)|结束旁听|解除(?:只听|静默)|取消旁听|退出旁听|不用(?:只听|旁听)|别只听|不要只听|接下来.*一起(?:讨论|聊|规划)|现在.*一起(?:讨论|聊|规划)|加入(?:我们|讨论))")

func deskText(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsPunct(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, text)
}

// A request for a brief pause must not start retaining a conversation.
func StartsDiscussion(text string) bool {
	return discussionStart.MatchString(deskText(text))
}

// Only an explicit, addressed request opens a new temporary discussion.
// A request for silence alone never enables quoting the room.
func SpokenDiscussion(text string) bool {
	clean := deskText(text)
	body := assistantName.ReplaceAllString(clean, "")
	named := body != clean
	return named && startListening.MatchString(body) && !strings.ContainsAny(text, quotedSpeech)
}

// Reconcile only a complete room command heard by both passes. A phonetic
// match alone never identifies the addressee or authorizes an invitation.
func CheckedDiscussionName(stream, text string, listening bool) string {
	if strings.ContainsAny(stream, quotedSpeech) || strings.ContainsAny(text, quotedSpeech) || !transcribedName.MatchString(text) {
		return text
	}
	fixed := transcribedName.ReplaceAllString(text, "小婷")
	if deskText(stream) == deskText(fixed) && (SpokenDiscussion(fixed) ||
		listening && EndsDiscussion(fixed) && ConversationControl(fixed, true, false) == Resume) {
		return fixed
	}
	return text
}

func CallsXiaoting(text string) bool {
	return assistantName.MatchString(deskText(text)) && InvitationEvidence(text)
}

func EndsDiscussion(text string) bool {
	clean := deskText(text)
	body := assistantName.ReplaceAllString(clean, "")
	named := body != clean
	stop := endListening.FindString(body)
	if stop == "" || strings.ContainsAny(text, quotedSpeech) || !named && (strings.Contains(stop, "加入") || strings.Contains(stop, "一起")) {
		return false
	}
	rest := body[len(stop):]
	return rest == "" || named && !notNow.MatchString(rest) && (explicitQuestion.MatchString(rest) || askSummary.MatchString(rest))
}

func IsCorrection(text string) bool { return changeOfMind.MatchString(deskText(text)) }

// The model cannot release listening on "你怎么看" alone. An invitation
// needs an unquoted addressee, a clear handover or a request to synthesize.
func InvitationEvidence(text string) bool {
	v := deskText(text)
	if notNow.MatchString(v) || quoted.MatchString(v) || strings.ContainsAny(text, quotedSpeech) {
		return false
	}
	return directName.MatchString(v) || startsWith(v, "请助手", "请小婷", "我说完了", "我讲完了", "现在可以回答了", "可以说了", "轮到你了", "你怎么看先讲", "请你总结", "请综合", "请你综合", "请总结", "你来总结", "请说说你的", "请帮我们总结", "请发表你的")
}

// A lone syllable can request a second opinion but never settle the floor.
func RedirectOnset(text string) bool {
	return text == "换" || text == "改" || text == "请" || text == "情"
}

func ConfirmsOnset(prefix, checked string) bool {
	clean := deskText(checked)
	if prefix == "情" {
		prefix = "请"
	}
	return strings.HasPrefix(clean, prefix) && redirect.MatchString(clean) &&
		!notNow.MatchString(clean) && SpeechSignal(checked, false, false) == Answer
}

var changeVerb = regexp.MustCompile("改成|改为|换成|换一?个")
var tentativeChange = regexp.MustCompile("^(?:[^不别没我他她]|我们|咱们)?(?:" + changeVerb.String() + ")")
var possibleSpokenChange = regexp.MustCompile("^换场(?:讲|说|聊|念).")

func PendingRedirect(text string) bool {
	clean := deskText(text)
	return (tentativeChange.MatchString(clean) || possibleSpokenChange.MatchString(clean)) &&
		SpeechSignal(text, false, false) == Infer
}

// A stream may confuse 换成 with 换场. Only independent audio recognition
// can settle the verb. A preview may have heard more of the same subject.
func CorrectedSpeechChange(stream, checked string, preview bool) bool {
	first, second := deskText(stream), deskText(checked)
	if !possibleSpokenChange.MatchString(first) || notNow.MatchString(second) || SpeechSignal(stream, false, false) != Infer ||
		SpeechSignal(checked, false, false) != Answer {
		return false
	}
	want := "换成" + strings.TrimPrefix(first, "换场")
	return second == want || preview && strings.HasPrefix(second, want)
}

// Only the same verb in an explicit request can settle an uncertain prefix.
func ConfirmsRedirect(stream, checked string) bool {
	verb := changeVerb.FindString(deskText(stream))
	return verb != "" && verb == changeVerb.FindString(redirect.FindString(deskText(checked))) &&
		SpeechSignal(checked, false, false) == Answer
}

// Partial speech can stop current playback only on positive evidence. In
// listen-only the same evidence is used for a one-shot invitation.
func SpeechSignal(text string, listening, strict bool) Floor {
	clean := deskText(text)
	if !strict && SpokenDiscussion(text) {
		return Listen
	}
	addressed := directName.MatchString(clean)
	value := directName.ReplaceAllString(clean, "")
	// Keep the vocative comma in “小婷，说说…”. Without punctuation, accept
	// an imperative like “小婷讲一个故事” but not reported speech.
	if addressed && !askByName.MatchString(value) && nameReport.MatchString(strings.Join(strings.Fields(text), "")) &&
		!startsWith(value, "说说", "讲讲", "说个", "说一个", "讲个", "讲一个", "回答一下", "回答吧", "说两句", "告诉我", "告诉我们") {
		return Ignore
	}
	if clean == "" || report(clean) || quoted.MatchString(clean) || !addressed && otherTarget.MatchString(clean) ||
		startsWith(clean, "你家", "你们家", "你俩", "你们俩", "你跟他", "你和他", "各位", "同事", "你刚才说", "他说的", "那个人") {
		return Ignore
	}
	if strings.ContainsAny(text, "“”‘’「」『』\"") {
		if addressed && directAdvice.MatchString(strings.TrimRight(text, "？。！? ")) && !strict {
			return Infer
		}
		return Ignore
	}
	if conditional.MatchString(value) && !addressed {
		return Ignore
	}
	if value == "" {
		return Ignore
	}
	switch value {
	case "我讲完了", "我说完了", "说完了", "讲完了", "嗯", "嗯嗯", "是", "对", "好的", "没错", "对的", "是的", "好", "哦", "知道了", "没问题", "谢谢":
		return Ignore
	}
	if a := agreement(value, addressed); a != Infer {
		return a
	}
	if strict {
		return Ignore
	}
	if startsWith(value, "不是问你", "这不是问你", "不要发言", "不用回答", "暂时别回答", "先别回答", "我没有问你", "没有叫你") {
		return Ignore
	}
	if listening {
		if addressed && askSummary.MatchString(value) && !notNow.MatchString(value) {
			return Invite
		}
		if !addressed && (value == "你觉得呢" || value == "你怎么看" || value == "你怎么想") {
			return Infer
		}
		if addressed && askByName.MatchString(value) || (addressed || startsWith(value, "我讲完了", "我说完了")) && directAdvice.MatchString(value) || explicitQuestion.MatchString(value) || value == "现在可以回答了" || value == "可以说了" || value == "轮到你了" {
			return Invite
		}
		if !addressed && IsCorrection(value) {
			return Contribute
		}
		if startsWith(value, "我建议", "我认为", "我觉得", "我的观点", "我想", "我更", "我改主意", "我不同意", "我赞成", "我倾向", "我这边", "我的预算", "我支持", "我反对", "我们改", "改成", "应该", "预算是", "时间改") && !addressed {
			return Contribute
		}
		return Infer
	}
	if addressed || redirect.MatchString(value) || startsWith(value, "请讲", "请你讲", "给我讲", "讲个", "讲一个", "不要讲", "请告诉我", "请给我", "帮我", "请帮我", "请解释", "请问", "再来一个") {
		return Answer
	}
	return Infer
}

// Only explicit changes to the speaking agreement have local precedence.
func agreement(value string, addressed bool) Floor {
	if startListening.MatchString(value) {
		return Listen
	}
	switch value {
	case "算了", "停下", "请停一下", "打住", "别说了", "停", "停止", "先停一下", "等一下", "稍等", "先停", "停一下", "别说话":
		return StopSpeaking
	case "旁听", "旁听一下", "你先别说话", "不要说话", "保持安静":
		return Listen
	}
	if startsWith(value, "别记错", "先别记错", "不要记错") {
		return Infer
	}
	if startsWith(value, "清除本次讨论", "清掉刚才的", "忘掉刚才的讨论", "别记", "先别记", "不要记", "停止记录") || forgetRecord.MatchString(value) {
		return ForgetNotes
	}
	if holdRelease.MatchString(value) || strings.Contains(value, "绝对静默") || strings.Contains(value, "严格静默") || strings.Contains(value, "即使") && strings.Contains(value, "不要回答") {
		return Strict
	}
	if startsWith(value, "不要让助手恢复", "不要恢复", "别恢复", "还不许", "不要解除", "不要结束旁听", "先不用回答", "先不回复") {
		return Listen
	}
	if conditional.MatchString(value) && keepTalking.MatchString(value) {
		return Ignore
	}
	if keepTalking.MatchString(value) || endListening.MatchString(value) {
		if strings.Contains(value, "再说") || strings.Contains(value, "先别回答") {
			return Listen
		}
		rest := strings.TrimPrefix(value, endListening.FindString(value))
		if strings.Contains(value, "先说说") || strings.Contains(value, "先讲") || strings.Contains(value, "请告诉") || explicitQuestion.MatchString(rest) || askSummary.MatchString(rest) {
			return Join
		}
		return Resume
	}
	if restriction.MatchString(value) || addressed && notNow.FindString(value) == value && value != "" {
		return Listen
	}
	return Infer
}

// ConversationControl applies negotiated silence and explicit controls.
// No positive signal, speaker match or wake word is needed for ordinary speech.
func ConversationControl(text string, listening, strict bool) Floor {
	if listening || strict {
		a := SpeechSignal(text, true, strict)
		if a == Infer && !strict {
			return Contribute
		}
		return a
	}
	clean := deskText(text)
	if strings.ContainsAny(text, quotedSpeech) || quoted.MatchString(clean) || report(clean) {
		// A quoted identity question cannot opt the speaker into readback.
		if _, question, ok := strings.Cut(clean, "小婷"); ok && ownName.MatchString(question) {
			return Ignore
		}
		return Answer
	}
	if SpokenDiscussion(text) || quietStart.MatchString(clean) {
		return Listen
	}
	addressed := directName.MatchString(clean)
	if !addressed && otherTarget.MatchString(clean) || nameReport.MatchString(clean) {
		return Answer
	}
	switch a := agreement(directName.ReplaceAllString(clean, ""), addressed); a {
	case Strict, Listen, StopSpeaking, ForgetNotes:
		return a
	}
	return Answer
}
