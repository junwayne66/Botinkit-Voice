package session

import (
	"context"
	"strings"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/intent"
)

// PolicyOptions is supplied by the authenticated host. Attribute and Inspect
// run on the session loop and use only facts already available locally.
type PolicyOptions struct {
	// Joint is an explicit speech-only profile for checked streaming candidates.
	// The host supplies a single EOU/response/domain decision, never an executor.
	Joint                func(context.Context, IntentInput) (intent.VoiceDecision, error)
	Intent               IntentPort
	Answer               AnswerPort
	Access               *access.Registry
	Attribute            func(TurnKey) Attribution
	OriginalCallKey      string
	ConnectionGeneration int
	ParseDestination     string
	AnswerDestination    string
	TurnTimeout          time.Duration
	// AccessChanges contains changes already applied to this call in Access.
	AccessChanges <-chan access.AccessChanged
	Recovery      *ResumeBinding
}

const (
	IntentParseAction   = "intent_parse"
	ModelAnswerAction   = "model.answer"
	ListenSummaryAction = "model.summarize"
)

type TurnKey struct {
	OriginalCallKey, ConversationID, TurnID, SegmentID, RequestID string
	ConnectionGeneration, Revision, PolicyVersion, ParseVersion   int
	InputEpoch                                                    uint16
	ScopeVersion                                                  int64
	Deadline                                                      time.Time
}

// Attribution is the host's evidence for the current input, separate from
// the addressee that a semantic parser may infer from the words.
type Attribution struct {
	Speaker, AddressedToAssistant bool
}

type ListenCondition string

const (
	ListenForInvitation ListenCondition = ""
	ListenForOpinion    ListenCondition = "opinion"
	ListenUntilFinished ListenCondition = "finished"
	ListenUntilResumed  ListenCondition = "resumed"
)

type TurnControl string

const (
	ControlListen TurnControl = "control.listen"
	ControlResume TurnControl = "control.resume"
	ControlWait   TurnControl = "control.wait"
	ControlStop   TurnControl = "control.stop"
)

type IntentInput struct {
	Key                     TurnKey
	Text, Policy            string
	ListenCondition         ListenCondition
	Waiting, ParsePermitted bool
	Attribution             Attribution
}

// IntentRestrictions carries the local rule outcome. An unavailable or
// invalid parse cannot undo these restrictions.
type IntentRestrictions struct {
	Control                       TurnControl
	ListenCondition               ListenCondition
	ResumeText                    string
	SuppressReply, SuppressRetain bool
}

type SpeechIntent string

const (
	IntentAnswer   SpeechIntent = "answer"
	IntentInvite   SpeechIntent = "invite.once"
	IntentFinished SpeechIntent = "finished"
)

// IntentCandidate contains only the speech projection of the semantic frame.
// Input is the part of the turn approved for consideration as a reply.
type IntentCandidate struct {
	IntentID, Input      string
	Speech               SpeechIntent
	AddressedToAssistant bool
}

type IntentPort interface {
	Inspect(IntentInput) IntentRestrictions
	Parse(context.Context, IntentInput, IntentRestrictions) (IntentCandidate, error)
}

type AnswerRequest struct {
	Key                           TurnKey
	DecisionID, IntentID, Purpose string
	Input, ListenContext          string
	Restrictions                  IntentRestrictions
}

type AnswerCandidate struct {
	Key              TurnKey
	DecisionID, Text string
}

// AnswerPort supplies text only. R3 owns visibility, synthesis and playback.
type AnswerPort interface {
	Answer(context.Context, AnswerRequest) (AnswerCandidate, error)
}

type turnPolicy struct {
	options      PolicyOptions
	version      int
	waiting      bool
	listen       ListenCondition
	resumeText   string
	finishedUsed bool
	retainDenied bool
	material     listenMaterial
	active       *policyTurn
}

type listenMaterial struct {
	grant   policyGrant
	expires time.Time
	text    string
}

type policyGrant struct {
	scope       access.Scope
	destination string
	action      string
}

func (s *session) policyGrant(action, destination string) policyGrant {
	if s.intent.options.Access == nil {
		return policyGrant{}
	}
	scope, _ := s.intent.options.Access.Resolve(s.callKey(), action)
	return policyGrant{scope: scope, destination: destination, action: action}
}

func (g policyGrant) allowed() bool {
	return g.scope.Private && g.scope.Require(g.action) == nil && g.scope.AllowsDestination(g.destination)
}

func (g policyGrant) affected(c access.AccessChanged) bool {
	return g.scope.Subject == c.Subject && g.scope.Workspace == c.Workspace && g.scope.Purpose == c.Purpose && g.scope.Version < c.ScopeVersion
}

func (s *session) callKey() string {
	if s.intent != nil && s.intent.options.OriginalCallKey != "" {
		return s.intent.options.OriginalCallKey
	}
	return s.sid + "/" + s.cid
}

func (s *session) policyKey(x *speech) TurnKey {
	p := s.intent
	generation := p.options.ConnectionGeneration
	if generation == 0 {
		generation = 1
	}
	return TurnKey{
		OriginalCallKey: s.callKey(), ConversationID: s.cid, ConnectionGeneration: generation,
		TurnID: x.id, SegmentID: x.segmentID, InputEpoch: x.epoch, Revision: x.revision,
		PolicyVersion: p.version, ParseVersion: 1,
	}
}

func (s *session) attribution(key TurnKey) Attribution {
	if attribute := s.intent.options.Attribute; attribute != nil {
		return attribute(key)
	}
	return Attribution{}
}

func (s *session) policyRestrictions(in IntentInput) IntentRestrictions {
	p := s.intent
	if !in.Attribution.Speaker {
		return IntentRestrictions{}
	}
	if in.Attribution.AddressedToAssistant {
		text := commandText(in.Text)
		if p.resumeText != "" && text == p.resumeText {
			return IntentRestrictions{Control: ControlResume}
		}
		if control := directControl(text); control != "" {
			return IntentRestrictions{Control: control}
		}
	}
	if p.options.Intent != nil {
		return p.options.Intent.Inspect(in)
	}
	return IntentRestrictions{}
}

func directControl(text string) TurnControl {
	// Keep internal punctuation and quotes when matching the whole utterance.
	switch text {
	case "你先听", "先听", "你先听我说":
		return ControlListen
	case "恢复对话", "恢复正常对话":
		return ControlResume
	case "等一下", "稍等", "我还没说完", "等我说完", "先别回答":
		return ControlWait
	}
	if policy, stop := policyCommand(text); policy == "listen_only" {
		return ControlListen
	} else if policy == "normal" {
		return ControlResume
	} else if stop {
		return ControlStop
	}
	return ""
}

func commandText(text string) string {
	return strings.TrimRight(strings.TrimSpace(text), "。！？!? .")
}

func (s *session) applyRestrictions(x *speech, text string, r IntentRestrictions, grant policyGrant) error {
	p := s.intent
	if r.SuppressRetain {
		p.retainDenied = true
		p.material = listenMaterial{}
	}
	before := s.policy
	switch r.Control {
	case ControlListen:
		// A later listen request cannot downgrade an existing strict condition.
		if s.policy == "normal" || p.listen != ListenUntilResumed && p.resumeText == "" {
			p.listen, p.resumeText = r.ListenCondition, commandText(r.ResumeText)
			p.finishedUsed = false
			p.material = listenMaterial{}
			if p.listen == ListenUntilFinished && !p.retainDenied && grant.allowed() && grant.scope.Require(ListenSummaryAction) == nil {
				p.material = listenMaterial{grant: grant, expires: time.Now().Add(10 * time.Minute)}
			}
		}
		s.policy = "listen_only"
	case ControlResume:
		if r.SuppressReply || p.resumeText != "" && commandText(text) != p.resumeText {
			return nil
		}
		if p.listen == ListenUntilResumed && p.resumeText == "" && commandText(text) != "恢复对话" && commandText(text) != "恢复正常对话" {
			return nil
		}
		s.policy = "normal"
		p.listen, p.resumeText, p.waiting = ListenForInvitation, "", false
		p.finishedUsed = false
		p.material = listenMaterial{}
	case ControlWait:
		p.waiting = true
	}
	if r.Control != "" {
		p.version++
	}
	if before != s.policy {
		return s.emit("conversation.response_policy", fields{"policy": s.policy, "turn_id": x.id, "revision": x.revision})
	}
	return nil
}

func (s *session) accessChanged(change access.AccessChanged) error {
	p := s.intent
	if p.material.grant.affected(change) {
		p.material = listenMaterial{}
	}
	if work := p.active; work != nil && (work.parse.affected(change) || work.answer.affected(change)) {
		s.stopPolicyTurn()
	}
	if x := s.speech; x != nil && x.follow != nil && x.follow.grant != nil && x.follow.grant.affected(change) {
		x.cancelFollow()
	}
	if r := s.retired; r != nil && r.grant != nil && r.grant.affected(change) {
		s.retired = nil
	}
	if r := s.reply; r != nil && r.grant != nil && r.grant.affected(change) {
		// Keep a pending stop receipt from a different grant.
		previous := s.retired
		err := s.cancel()
		s.retired = previous
		return err
	}
	return nil
}
