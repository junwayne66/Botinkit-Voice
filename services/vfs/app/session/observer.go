package session

import (
	"strconv"
	"time"
)

// Observer receives immutable evidence in call order. The host must enqueue
// promptly, authorize by the trusted call binding and never perform I/O here.
// Neither receiving an Event nor a device ticket grants action permission.
type Observer func(Event)

type Event struct {
	Kind, EventID, SessionID, ConversationID, ConnectionID, OriginalCallKey string
	TurnID, SegmentID, ResponseID, ItemID                                   string
	Text, Reason, Alignment, Method, Policy, ClockSegment                   string
	Revision                                                                int
	InputEpoch, Epoch                                                       uint16
	AckSeq, PositionMS, PlayedMS                                            int64
	Final, EndConfirmed                                                     bool
	ErrorBoundMS                                                            *int64
	OccurredAt                                                              time.Time
}

func (s *session) observe(e Event) {
	if s.observer == nil || s.cid == "" {
		return
	}
	s.observer(s.stamp(e))
}

func (s *session) stamp(e Event) Event {
	s.observed++
	e.SessionID, e.ConversationID, e.ConnectionID = s.sid, s.cid, s.connectionID
	e.OriginalCallKey = s.callKey()
	e.EventID = s.sid + "/e-" + strconv.Itoa(s.observed)
	e.Policy = s.policy
	e.OccurredAt = time.Now()
	return e
}
