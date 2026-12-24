package intent

import "testing"

func TestDiscussionFloor(t *testing.T) {
	for _, c := range []struct {
		text              string
		listening, strict bool
		want              Floor
	}{
		{"小婷，你先旁听，等我问你再说。", false, false, Listen},
		{"小婷，请给我讲一个故事。", false, false, Answer},
		{"小婷，你怎么看？", true, false, Invite},
		{"小婷你觉得呢？", true, false, Invite},
		{"小婷认为怎么样？", true, false, Invite},
		{"小婷觉得呢？", true, false, Invite},
		{"小婷认为怎么样？", true, true, Ignore},
		{"小婷，你怎么看？", true, true, Ignore},
		{"他问小婷，你怎么看？", true, false, Ignore},
		{"小婷说过，先听我们说。", false, false, Ignore},
		{"小婷说，你怎么看？", true, false, Ignore},
		{"小婷问你怎么看。", true, false, Ignore},
		{"小婷认为可以恢复对话。", true, false, Ignore},
		{"小婷建议先让他发言。", false, false, Ignore},
		{"小婷的意思是现在可以回答了。", true, false, Ignore},
		{"小婷，说说你的看法。", true, false, Invite},
		{"小婷讲一个故事。", false, false, Answer},
		{"小婷说说你的想法。", false, false, Answer},
		{"小婷，没错。", false, false, Ignore},
		{"小婷，恢复正常对话。", true, false, Resume},
		{"助手，如果预算到五十万，你怎么看？", true, false, Invite},
		{"助手，根据刚才说的情况，你怎么看？", true, false, Invite},
		{"助手，如果他说你怎么看，不要回答。", true, false, Ignore},
		{"小王问“你怎么看”", true, false, Ignore},
		{"我说恢复对话前，任何问题都先别答", false, false, Strict},
		{"我刚问了下同事，他说恢复正常对话", true, false, Ignore},
		{"助手，先别回答，还是继续听", true, false, Listen},
		{"助手，你怎么看？不，先别回答。", true, false, Listen},
		{"我讲完了，你怎么看？答完继续听", true, false, Invite},
		{"我讲完了。", true, false, Ignore},
		{"我想先听音乐再去跑步", false, false, Infer},
		{"你想先听音乐吗", false, false, Infer},
		{"你觉得呢？", true, false, Infer},
		{"AirPods 怎么连", false, false, Infer},
		{"AI，你怎么看？", true, false, Invite},
		{"不要让助手恢复对话", true, false, Listen},
		{"等我说恢复对话再回答", true, false, Strict},
		{"如果说恢复正常对话会怎么样", true, false, Ignore},
		{"先别说了，等我叫你再说", false, false, Listen},
		{"你能帮我把伞递给她吗", false, false, Infer},
		{"你先听我们聊，等我邀请你再说。", false, false, Listen},
		{"助手，我们刚才讨论的“春游”你有什么建议", true, false, Infer},
		{"助手你觉得呢", true, false, Invite},
		{"我们明天去哪里？", true, false, Infer},
		{"你先听我们商量，待会儿再给意见", false, false, Listen},
		{"我们先捋一遍，你先听着", false, false, Listen},
		{"你先听，等我问你怎么看再说", false, false, Listen},
		{"不要说话，保持绝对静默", false, false, Strict},
		{"他说让你先听", false, false, Ignore},
		{"他问助手，你怎么看？", true, false, Ignore},
		{"小王，你觉得呢？", false, false, Ignore},
		{"你家小猫多大了？", false, false, Ignore},
		{"你先别回答，我还没有说完。", false, false, Listen},
		{"没错", false, false, Ignore},
		{"助手，综合一下大家的意见呢？", true, false, Invite},
		{"你怎么看，先讲最大的风险", true, false, Invite},
		{"助手，你怎么看", true, true, Ignore},
		{"助手，现在不要给建议。", true, false, Listen},
		{"我觉得我们坐火车，票价最低。", true, false, Contribute},
		{"我们改到明天早上九点吧。", true, false, Contribute},
		{"小李，你觉得去哪儿好？", true, false, Ignore},
		{"别只听，接下来一起讨论", true, false, Resume},
		{"接下来咱们一起规划吧，先说说路线", true, false, Join},
		{"恢复正常对话。", true, true, Resume},
		{"请改成讲另一个故事", true, false, Infer},
		{"请换一个故事", true, true, Ignore},
		{"你能换成别的吗", true, false, Infer},
		{"换成讲小猫", false, false, Answer},
		{"请讲一个小刺猬的故事", false, false, Answer},
		{"请告诉我一加一等于几？", false, false, Answer},
		{"先别记，清掉刚才的讨论", true, false, ForgetNotes},
		{"有人在问，谁能告诉我怎么走？", false, false, Ignore},
		{"我明天第一次面试，有点紧张。", false, false, Infer},
	} {
		got := SpeechSignal(c.text, c.listening, c.strict)
		if got != c.want {
			t.Errorf("%q got %s want %s", c.text, got, c.want)
		}
	}
}
func TestOrdinarySpeechNeedsNoPositiveSignal(t *testing.T) {
	for _, text := range []string{"不要保存这个文件", "如果太难了就不要回答了", "嗯，买吧", "她说想去拍照，我该怎么安排？", "如果明天有雨怎么办", "换成两个人的呢", "我妈又说去哪都行", "听我说，明天天气怎么样？", "小婷，先别说价钱，帮我看看尺寸", "小婷，算了，改成两人吧", "小婷，我想先听音乐，之后再去散步，怎么安排？"} {
		if ConversationControl(text, false, false) != Answer {
			t.Fatal(text)
		}
	}
}

func TestDirectOwnName(t *testing.T) {
	for _, line := range []string{"你知道我叫什么吗？", "小婷，我叫什么名字？", "请问，你还记得我的名字吗？", "小婷，你认得我是谁吗？", "你知道我的名字吗", "我叫什么呀？"} {
		if !DeskOwnName(line) {
			t.Errorf("missed %q", line)
		}
	}
	for _, line := range []string{"你叫什么名字？", "小婷你知道他叫什么吗", "我叫什么你都别说", "你知道我叫什么吗？别告诉他们", "他说你知道我叫什么吗", "“我叫什么”", "请告诉大家我是谁", "小明，你知道我叫什么吗", "我是谁的朋友", "说说我的身份介绍", "如果我问你我叫什么呢", "我叫什么你就叫什么", "我的名字", "我的称呼啊"} {
		if DeskOwnName(line) {
			t.Errorf("unexpected disclosure for %q", line)
		}
	}
}

func TestAbandoningOneReplyDoesNotImposeSilence(t *testing.T) {
	for _, text := range []string{"算了", "小婷，算了"} {
		if got := ConversationControl(text, false, false); got != StopSpeaking {
			t.Errorf("%s %v", text, got)
		}
	}
}

func TestSpokenDiscussionCommands(t *testing.T) {
	for _, text := range []string{"小婷，开始旁听。", "小婷，请进入旁听模式。", "小婷，你开始旁听吧。", "你好小婷，开始旁听。", "小婷，开始旁听，不要说话。", "请小婷开始旁听。", "嗯，小婷，请开始旁听。"} {
		if !SpokenDiscussion(text) || ConversationControl(text, false, false) != Listen || SpeechSignal(text, false, false) != Listen {
			t.Errorf("not silent: %s", text)
		}
	}
	for _, text := range []string{"小婷，你怎么看？", "小婷，你怎么想？", "小婷，帮我们总结一下。", "小婷，请你帮大家总结一下刚才的讨论。", "小婷，能不能帮我们归纳一下？", "小婷，你觉得怎么样？", "小婷，你说呢？", "小婷，你有什么想法？", "小婷，你来讲两句。"} {
		if ConversationControl(text, true, false) != Invite || ConversationControl(text, true, true) == Invite {
			t.Errorf("wrong one-shot: %s", text)
		}
	}
}

func TestUncertainListenAddressCannotGrantOrPrompt(t *testing.T) {
	for _, text := range []string{"进入旁听。", "小田开始旁听。", "小停，开始旁听。", "啊，你开始旁听吧。", "暂停。开始旁听。", "夏天开始旁听。", "进入旁听，不需要我回答。"} {
		if SpokenDiscussion(text) || ConversationControl(text, false, false) != Listen {
			t.Errorf("need a quiet fallback for %s", text)
		}
	}
	for _, text := range []string{"不开始旁听。", "小婷，别开始旁听。", "我想知道你为什么没开始旁听。", "他说小婷开始旁听。", "如果小婷开始旁听怎么办？", "小婷开始旁听了吗？", "小田开始旁听之后我们去哪儿？", "“小婷，开始旁听”。"} {
		if SpokenDiscussion(text) || ConversationControl(text, false, false) == Listen {
			t.Errorf("unexpected mode change for %s", text)
		}
	}
}
