package model

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
	"vfs.local/server/app/harness/tasks"
)

// The companion publishes only capabilities actually discovered via tools/list.
type desktopTools struct {
	Names []string
	Files []string
	Pages map[string]string
}

// A fresh, session-issued snapshot. A model cannot opt in to more capabilities.
type Scope struct {
	Allow, Tasks bool
	AutoMemory   bool
	Memories     []string
	RepairOnly   bool // A normal reply with competing transcripts can repair speech but cannot use tools.
	Disputed     bool
	Reading      bool
	Evidence     []string
	Recent       func() []tasks.Status
	Read         func(context.Context, string, string, string) (string, error)
}

type schema = map[string]any

func function(name, description string, properties schema) schema {
	required := make([]string, 0, len(properties))
	for key := range properties {
		required = append(required, key)
	}
	slices.Sort(required)
	return schema{"name": name, "description": description,
		"parameters": schema{"type": "object", "properties": properties, "required": required, "additionalProperties": false}}
}

func (d *desktopCall) available(s Scope, board bool) []schema {
	speech := schema{"text": schema{"type": "string"}}
	if s.AutoMemory {
		speech["memory"] = schema{"type": "object", "properties": schema{
			"kind":  schema{"type": "string", "enum": []string{"none", "preference", "decision", "forget"}},
			"topic": schema{"type": "string", "maxLength": 20},
		}, "required": []string{"kind", "topic"}, "additionalProperties": false}
	}
	tools := []schema{function("speak", "把一句自然的口语回答说给用户听。普通聊天、无需查资料的问题、缺少信息的追问，或根据已有确切回执给用户的结论。只给最终答案。资料还没查完时不能选这个动作，必须先调用实际工具。禁止回复接下来要做什么。", speech)}
	if s.Disputed || !s.Allow {
		return tools
	}
	tools = append(tools, function("stay_quiet", "仅当这句话明确是说给旁人听或纯背景闲谈时安静。问句、改口、接着上一问的简短回答都要回应。", schema{}))

	if board {
		tools = append(tools, boardTool["function"].(schema))
	}
	catalog := d.link.tools
	if s.Reading {
		catalog = desktopTools{}
	}
	if slices.Contains(catalog.Names, "list_directory") {
		tools = append(tools, function("list_directory", "列出本机共享资料的文件名，仅用户询问目录时使用。", schema{}))
	}
	if slices.Contains(catalog.Names, "read_text_file") && len(catalog.Files) > 0 {
		tools = append(tools, function("read_text_file", "读取本机共享资料指定文件的原文。涉及已有数据先查证，必要时读取多份资料。", schema{"path": schema{"type": "string", "enum": catalog.Files}}))
	}
	if slices.Contains(catalog.Names, "browser_navigate") && len(catalog.Pages) > 0 {
		urls := make([]string, 0, len(catalog.Pages))
		for _, url := range catalog.Pages {
			urls = append(urls, url)
		}
		slices.Sort(urls)
		pages, _ := json.Marshal(catalog.Pages)
		tools = append(tools, function("browser_navigate", "在独立浏览器打开公开书签并读页面，仅用于用户要求的网页查证。地址按书签原样传入："+string(pages), schema{"url": schema{"type": "string", "enum": urls}}))
	}
	if slices.Contains(catalog.Names, "browser_search") {
		tools = append(tools, function("browser_search", "在浏览器搜索公开网页。用户明确说谷歌或 Google 时 engine 选 google，未指定引擎和指定三六零时选 360。query 保留完整搜索词及限定条件，按原文逐字提取，只去掉指令、引擎、外层引号与句末标点。不要从记忆、文件或历史补词。", schema{
			"engine": schema{"type": "string", "enum": []string{"google", "360"}},
			"query":  schema{"type": "string", "minLength": 1, "maxLength": 160},
		}))
	}
	if s.Tasks {
		tools = append(tools,
			function("set_timer", "用户明确要求计时或倒计时提醒。换算为秒。提出后还需用户点击确认，完成时在任务栏提示。", schema{"seconds": schema{"type": "integer", "minimum": 1, "maximum": 86400}}),
			function("save_note", "用户本句明确要求保存笔记时直接安排，主动挂断后才写文件。text 必须逐字摘取本句完整笔记正文，保留否定词、数字和原话，不含指令或“内容是”。正文不明时请用户把保存笔记与正文连起来说。个人记忆不使用它。", schema{"text": schema{"type": "string", "maxLength": 350}}),
			function("list_tasks", "询问是否完成、进度、打开或查看上次的成果时，查询本机任务状态并展示任务入口。只向用户说明结果和入口，用户点击任务里的查看按钮可在本机打开笔记。你读不到私人正文。", schema{}))
	}
	return tools
}

// This is a read-only port. Nothing from the user's transcript chooses an
// executable, a server, a filesystem root or an arbitrary destination.
func (c *desktopCall) Read(ctx context.Context, name, args string) (string, error) {
	d := c.link
	var a map[string]string
	invalid := fail("tool", "not_available")
	if !slices.Contains(d.tools.Names, name) || json.Unmarshal([]byte(args), &a) != nil || a == nil {
		return "", invalid
	}
	switch name {
	case "list_directory":
		if len(a) != 0 {
			return "", invalid
		}
	case "read_text_file":
		if len(a) != 1 || !slices.Contains(d.tools.Files, a["path"]) {
			return "", invalid
		}
	case "browser_navigate":
		valid := false
		for _, v := range d.tools.Pages {
			if v != "" && a["url"] == v {
				valid = true
			}
		}
		if len(a) != 1 || !valid {
			return "", invalid
		}
	case "browser_search":
		if !validSearch(a) {
			return "", invalid
		}
	default:
		return "", invalid
	}
	data, _ := json.Marshal(schema{"name": name, "args": a})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+d.base+"/v1/tools/call", bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.do(req)
	if err != nil {
		return "", fail("tool", "unreachable")
	}
	defer resp.Body.Close()
	var result struct {
		OK      bool
		Text    string
		Stage   string
		Timeout bool
	}
	b, err := boundedBody(resp.Body, "tool", 48<<10)
	if err != nil || resp.StatusCode != http.StatusOK || json.Unmarshal(b, &result) != nil {
		return "", fail("tool", "read_failed")
	}
	if !result.OK || strings.TrimSpace(result.Text) == "" {
		if (name == "browser_navigate" || name == "browser_search") && slices.Contains([]string{"launch", "navigation", "focus", "snapshot", "verification", "results"}, result.Stage) {
			if result.Timeout {
				return "", fail("tool", result.Stage+"_timeout")
			}
			return "", fail("tool", result.Stage+"_failed")
		}
		return "", fail("tool", "read_failed")
	}
	return result.Text, nil
}

// A shared catalogue alone is not a request. Check only a proposed read,
// against the current turn, never against history or returned document text.
func (d desktopTools) requested(text, name string, raw json.RawMessage) bool {
	var a map[string]string
	if json.Unmarshal(raw, &a) != nil || a == nil {
		return false
	}
	return d.allowsRead(text, name, a)
}

func (d desktopTools) allowsRead(text, name string, a map[string]string) bool {
	if name == "browser_search" {
		engine, topic := searchTarget(text)
		return engine != "" && validSearch(a) && a["engine"] == engine && (topic == a["query"] || strings.TrimSuffix(topic, "吗") == a["query"])
	}
	if name == "browser_navigate" {
		// Opening the browser to search doesn't authorize a bookmark.
		// A separate "然后打开…" clause can still request one.
		text = strings.TrimSpace(text)
		if lead := searchLead.FindString(text); lead != "" {
			_, text, _ = strings.Cut(text[len(lead):], "然后")
			_, named := d.sources(text)
			if len(named) != 1 || a != nil && named[0] != a["url"] {
				return false
			}
		}
	}
	// ASR can split a restarted noun across a comma. Do not join other
	// clauses: a withdrawal or a different target must remain independent.
	text = restartedWebWord.ReplaceAllString(text, "$1")
	allowed := false
	for _, clause := range readClauses.Split(text, -1) {
		clause = strings.TrimSpace(clause)
		denied := denyRead.MatchString(readQuestion.Replace(clause))
		if withdrawRead.MatchString(clause) {
			allowed = false
			continue
		}
		// Sentence ASR may add 《》. A title can name a target but the
		// request to open it must come from outside the title.
		asked := askRead.MatchString(bookTitle.ReplaceAllString(clause, " ")) || name == "list_directory" && directoryQuestion.MatchString(clause)
		if !denied && (!asked || strings.ContainsAny(clause, "“”‘’「」『』\"") || definition.MatchString(clause)) {
			continue
		}
		files, pages := d.sources(clause)
		var target bool
		switch name {
		case "list_directory":
			target = dirSource.MatchString(clause)
		case "browser_navigate":
			// Without a web noun, require "打开" and the full bookmark title.
			// A topic shared with a bookmark isn't permission to browse.
			target = browserSource.MatchString(clause)
			if !target && len(pages) == 1 && len(files) == 0 {
				for title, url := range d.Pages {
					if pages[0] == url && strings.HasSuffix(spokenPage(clause), "打开"+spokenPage(title)) {
						target = true
						break
					}
				}
			}
			target = target && (a == nil || len(pages) == 0 || slices.Contains(pages, a["url"]))
		case "read_text_file":
			// A spoken description may name a document in another language.
			// A literal title, when present, takes precedence over that cue.
			target = slices.Contains(files, a["path"]) || (len(files) == 0 && fileSource.MatchString(clause))
		}
		if denied {
			// A generic withdrawal cancels an earlier request, not a later named one.
			if target {
				return false
			}
			if len(files)+len(pages) == 0 && !anySource.MatchString(clause) {
				allowed = false
			}
		} else if target {
			allowed = true
		}
	}
	return allowed
}

// Search sends text off this Mac. Bind the proposed destination and query to
// the current request, never to a previous result, note or remembered detail.
const engineNames = `谷歌|google|三六零|360`

var searchLead = regexp.MustCompile(`(?i)^(?:(?:小婷|嗯|请|麻烦|能不能|可以|能否|你|帮我|给我|替我|打开|浏览器|上网|网上|用|在|再|一下|然后)[，,。\s]*)*(?:(` + engineNames + `)\s*(?:上|里)?[，,\s]*)?搜(?:索|一搜|搜)?(?:一下|下)?[，,：:\s]*`)

var searchVia = regexp.MustCompile(`(?i)[，,。\s]*(?:请)?(?:使用|用|通过)(` + engineNames + `)(?:来?搜(?:索|一搜|搜)?(?:一下|下)?)?[吗吧呢]?$`)
var engineDirective = regexp.MustCompile(`(?i)(?:^|\s)(?:使用|用|通过)(?:` + engineNames + `|必应|bing|百度|搜狗)(?:来?搜(?:索|一搜|搜)?(?:一下|下)?)?[吗吧呢]?(?:谢谢)?$`)

func validSearch(a map[string]string) bool {
	q := a["query"]
	return len(a) == 2 && (a["engine"] == "google" || a["engine"] == "360") &&
		q != "" && q == strings.TrimSpace(q) && utf8.RuneCountInString(q) <= 160 && !strings.ContainsAny(q, "\r\n\x00")
}

func searchTarget(text string) (string, string) {
	text = strings.TrimSpace(text)
	m := searchLead.FindStringSubmatch(text)
	if m == nil {
		return "", ""
	}
	const trim = " ，,。！？!?“”‘’「」『』《》\""
	topic := strings.Trim(text[len(m[0]):], trim)
	engine := m[1]
	if via := searchVia.FindStringSubmatch(topic); via != nil {
		if engine != "" {
			return "", ""
		}
		engine = via[1]
		topic = strings.Trim(strings.TrimSuffix(topic, via[0]), trim)
	}
	if topic == "" || strings.HasPrefix(topic, "是什么") {
		return "", ""
	}
	for _, clause := range readClauses.Split(topic, -1) {
		clause = strings.TrimSpace(clause)
		if withdrawRead.MatchString(clause) || denyRead.MatchString(readQuestion.Replace(clause)) ||
			engineDirective.MatchString(clause) {
			return "", ""
		}
	}
	if query, _, separate := strings.Cut(topic, "然后打开"); separate {
		topic = strings.Trim(query, trim)
	}
	if topic == "" || utf8.RuneCountInString(topic) > 160 {
		return "", ""
	}
	if engine == "谷歌" || strings.EqualFold(engine, "google") {
		return "google", topic
	}
	return "360", topic
}

// Match whole titles, longest first. Neither 行李箱 nor 行李限重
// requests the similarly named 行李单.
func (d desktopTools) sources(clause string) (files, pages []string) {
	spoken := spokenPage(clause)
	for title, url := range d.Pages {
		// A shortened article title narrows the permitted URLs and the receipts
		// required. Only a web request or a full bookmark can grant navigation.
		_, article, _ := strings.Cut(title, "·")
		short := spokenPage(article)
		if strings.Contains(spoken, spokenPage(title)) || short != "" && strings.Contains(spoken, short) {
			pages = append(pages, url)
		}
	}
	sorted := slices.Clone(d.Files)
	slices.SortFunc(sorted, func(a, b string) int { return len(stem(b)) - len(stem(a)) })
	for _, file := range sorted {
		title := stem(file)
		if _, rest, found := strings.Cut(clause, title); title != "" && found && titleEnd.MatchString(rest) {
			files = append(files, file)
			clause = strings.ReplaceAll(clause, title, " ")
		}
	}
	return files, pages
}

func spokenPage(s string) string { return pageSpelling.Replace(strings.ToLower(s)) }

func stem(file string) string { return strings.TrimSuffix(file, path.Ext(file)) }

const readVerb = `(?:[查读看翻找列搜]|打开|浏览|核对|对比|比较)`

var (
	pageSpelling     = strings.NewReplacer(" ", "", "·", "的", "《", "", "》", "")
	bookTitle        = regexp.MustCompile(`《[^》]*》`)
	restartedWebWord = regexp.MustCompile(`网[，,]\s*(网[页站址])`)
	readClauses      = regexp.MustCompile(`[，,。；;！？!?]`)
	withdrawRead     = regexp.MustCompile(`^(?:那就?|还是)?先?(?:算了|不用了?|不要了?|不必了?|别了|取消|不需要了?)+[吧啊呀]?(?:谢谢)?$`)
	askRead          = regexp.MustCompile(`(?:^|\s|请|你|帮我|给我|替我|先|再|然后|接着|随后|分别|顺便|直接|继续|小婷)(?:能不能|能否|能|可以|可否|麻烦|帮忙)?` + readVerb)
	titleEnd         = regexp.MustCompile(`^(?:$|[[:space:][:punct:]\p{P}吗吧呀呢啊的和与及里中上就还是有写]|文件|文档|资料|表格|清单|然后|告诉)`)
	// A negative before the verb wins over an embedded “你打开”.
	// Count “能不能” as a question while retaining any separate veto.
	readQuestion      = strings.NewReplacer("能不能", "能", "可不可以", "可以")
	denyRead          = regexp.MustCompile(`(?:[不甭勿莫]|没(?:有)?[让请叫要]|无需|禁止|取消|(?:^|[^分区特告])别).*` + readVerb)
	directoryQuestion = regexp.MustCompile(`^(?:(?:你|我们|这里|共享|共享目录|目录)(?:里|中)?都?)?有(?:哪些文件|什么文件)$|^(?:共享)?目录(?:里|中)都?有什么$`)
	definition        = regexp.MustCompile(`什么是|是什么意思`)
	dirSource         = regexp.MustCompile(`目录|有哪些文件|有什么文件|文件列表`)
	browserSource     = regexp.MustCompile(`链接|网页|网站|书签|网址|浏览器|官网`)
	fileSource        = regexp.MustCompile(`(?:文件|资料|文档|清单|表格)(?:里|中|上|吧|吗|呢|啊|内容|正文|$)`)
	anySource         = regexp.MustCompile(dirSource.String() + "|" + browserSource.String() + "|" + fileSource.String())
)

// A previous turn's evidence can answer a follow-up, but cannot attest to
// opening a page now. The speech check never grants permission to run a tool.
type readReceipts struct {
	openRequested     bool
	searchRequested   bool
	searchDenied      bool
	askedToRead       bool
	requestedPages    []string
	catalog           desktopTools
	current, previous []string
}

const webAction = "(?:打开|点开|访问|浏览|加载|进入|跳转|载入|导航)"

var (
	// "需要我帮你打开吗" is an offer. A completed action can omit
	// the noun ("已经打开研学指南了"), even following a denied request.
	openClaim    = regexp.MustCompile(`(?:已经?|成功)(?:为你|帮你)?(?:重新|再次)?` + webAction)
	openedPage   = regexp.MustCompile(webAction + `(?:好了?|成功|了)`)
	searchSource = regexp.MustCompile(`(?i)搜索结果|搜索引擎|上网|网上|` + engineNames)
	searchClaim  = regexp.MustCompile(`(?:已经?|成功|刚刚|刚才)[^。，,]{0,12}搜|(?:搜(?:索)?|查(?:询)?|找)(?:到|过|好了|了|成功)|搜索结果(?:显示|是|有)`)
	fileClaim    = regexp.MustCompile(`(?:已经?|成功)(?:为你|帮你)?(?:读[取过完]|查阅)|(?:读取|查阅)(?:了|完成|成功)`)
	pastRead     = regexp.MustCompile(`之前|此前|上次|先前|上一轮`)
	newRead      = regexp.MustCompile(`重新|再次|这次|刚刚|这回|本次`)
)

// The same compact method:arguments key deduplicates a read and proves
// which source was actually read. Never search the returned document for it.
func (r readReceipts) attests(clause, method string, targets []string) bool {
	keys := r.current
	if pastRead.MatchString(clause) && !newRead.MatchString(clause) {
		keys = r.previous
	} else if method == "browser_navigate" && len(targets) == 0 {
		// "已经打开了" omits the title, not its requirement for a receipt.
		targets = r.requestedPages
	}
	var seen []string
	for _, receipt := range keys {
		args, ok := strings.CutPrefix(receipt, method+":")
		if !ok {
			continue
		}
		if len(targets) == 0 {
			return true
		}
		args, _, _ = strings.Cut(args, " → ")
		var a map[string]string
		if json.Unmarshal([]byte(args), &a) == nil {
			seen = append(seen, a["url"], a["path"])
		}
	}
	for _, target := range targets {
		if !slices.Contains(seen, target) {
			return false
		}
	}
	return len(targets) > 0
}

func (r readReceipts) missing(text string) string {
	// No wording or past evidence can fulfil a fresh search.
	if r.searchRequested {
		if !r.attests("", "browser_search", nil) {
			return "这次没能确认搜索结果。"
		}
		if r.openRequested && !r.attests("", "browser_navigate", nil) {
			return "搜索结果已打开，但还没打开指定的书签。"
		}
	}
	for _, clause := range readClauses.Split(text, -1) {
		files, pages := r.catalog.sources(clause)
		searchMention := r.searchDenied || searchSource.MatchString(clause) || browserSource.MatchString(clause)
		if !r.searchRequested && searchMention && len(files) == 0 && !fileClaim.MatchString(clause) &&
			searchClaim.MatchString(clause) && (r.searchDenied || !r.attests(clause, "browser_search", nil)) {
			return "这次没能确认搜索结果。"
		}
		// The same verbs appear in ordinary narration ("我已经打开了房门").
		if !r.askedToRead && !anySource.MatchString(clause) &&
			len(files)+len(pages) == 0 && !(len(r.previous) > 0 && pastRead.MatchString(clause)) {
			continue
		}
		pageMention := r.openRequested || browserSource.MatchString(clause) || len(pages) > 0
		if (!r.searchRequested || r.openRequested && len(pages) > 0) && (openClaim.MatchString(clause) || pageMention && openedPage.MatchString(clause)) &&
			!r.attests(clause, "browser_navigate", pages) {
			return "这次没能打开网页。"
		}
		if fileClaim.MatchString(clause) {
			if len(files) == 0 && dirSource.MatchString(clause) && r.attests(clause, "list_directory", nil) {
				continue
			}
			if !r.attests(clause, "read_text_file", files) {
				return "这次没能读到文件。"
			}
		}
	}
	return ""
}

// The queue is newest first. Never hand a receipt back to a generative
// model to paraphrase success, or pass it identifiers or private notes.
func taskReceipt(items []tasks.Status) string {
	if len(items) == 0 {
		return "没有查到任务记录。"
	}
	latest := map[string]bool{}
	var results []string
	for _, item := range items {
		if latest[item.Kind] {
			continue
		}
		latest[item.Kind] = true
		speech := taskSpeech[item.Kind][item.State]
		if speech == "" {
			speech = "暂时无法确认任务结果。"
		}
		results = append(results, speech)
	}
	if len(items) == 1 {
		return results[0]
	}
	return "最新进度，" + strings.Join(results, "") + "其他记录可以在任务里查看。"
}

var taskSpeech = map[string]map[string]string{
	"save_note": {
		"waiting": "笔记等待挂断后保存。", "scheduled": "笔记等待保存。", "running": "笔记正在保存。",
		"interrupted": "笔记任务已中断。", "cancelled": "笔记已取消，未保存。", "done": "笔记已保存。", "failed": "笔记保存失败。",
	},
	"set_timer": {
		"scheduled": "计时已安排。", "running": "正在结束计时。", "cancelled": "计时已取消。",
		"done": "计时已结束。", "failed": "计时失败。", "interrupted": "计时已中断。",
	},
}
