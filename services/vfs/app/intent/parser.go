package intent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// ParseVersion identifies the C03 vocabulary and bounds used by this parser.
const ParseVersion = 1

const (
	maxPayloadBytes = 16 * 1024
	permissionUse   = "intent_parse"
)

// Parse uses the restrictions already registered by the host. It checks the
// live key before work and again before returning a frame.
func (p Parser) Parse(ctx context.Context, input IntentInput, limits Restrictions) (IntentFrame, error) {
	now := p.Now
	if now == nil {
		now = time.Now
	}
	if err := p.check(ctx, input.Key, now); err != nil {
		return IntentFrame{}, err
	}
	if input.Permission.ScopeVersion != input.Key.ScopeVersion {
		return IntentFrame{}, ErrStale
	}
	if input.Key.ParseVersion != ParseVersion || strings.TrimSpace(input.Text) == "" ||
		len(input.Text) > maxPayloadBytes || !utf8.ValidString(input.Text) {
		return IntentFrame{}, ErrUnavailable
	}
	spoken := scan(input.Text)
	expected := inspect(input, spoken)
	if limits.Kind != expected.Kind || !sameKey(limits.Key, input.Key) ||
		!reflect.DeepEqual(limits.Restrictions, expected.Restrictions) {
		return IntentFrame{}, ErrStale
	}
	frame, local := localFrame(input, spoken)
	if !local {
		var err error
		frame, err = p.parseModel(ctx, input, expected, spoken, now)
		if err != nil {
			return IntentFrame{}, err
		}
	}
	if err := p.check(ctx, input.Key, now); err != nil {
		return IntentFrame{}, err
	}
	frame.Key = input.Key
	return frame, nil
}

func (p Parser) parseModel(ctx context.Context, input IntentInput, limits Restrictions, spoken transcript, now func() time.Time) (IntentFrame, error) {
	if !input.Permission.Permitted || input.Permission.Purpose != permissionUse || input.Source != "speaker" ||
		slices.ContainsFunc(limits.Restrictions, func(r Restriction) bool { return r.Purpose == permissionUse }) {
		return IntentFrame{}, ErrNotPermitted
	}
	if p.Model == nil {
		return IntentFrame{}, ErrUnavailable
	}
	request := ModelInput{
		Text: input.Text, Mode: input.Mode, Source: input.Source, Addressee: input.Addressee,
		Disputed: slices.Clone(input.Disputed), VisibleRefs: slices.Clone(input.VisibleRefs),
		Capabilities: slices.Clone(input.Capabilities), Restrictions: limits.Restrictions,
	}
	data, err := json.Marshal(request)
	if err != nil || len(data) > maxPayloadBytes {
		return IntentFrame{}, ErrUnavailable
	}
	if err := p.check(ctx, input.Key, now); err != nil {
		return IntentFrame{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, input.Key.Deadline.Sub(now()))
	defer cancel()

	body, err := p.callModel(ctx, request)
	if failure := p.check(ctx, input.Key, now); failure != nil {
		return IntentFrame{}, failure
	}
	if err != nil {
		return IntentFrame{}, modelError(err)
	}
	return decode(body, input, spoken)
}

func (p Parser) callModel(ctx context.Context, request ModelInput) (string, error) {
	type result struct {
		body string
		err  error
	}
	replies := make(chan result, 1)
	go func() {
		if ctx.Err() == nil {
			body, err := p.Model(ctx, request)
			replies <- result{body, err}
		}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case reply := <-replies:
		return reply.body, reply.err
	}
}

func (p Parser) check(ctx context.Context, key Key, now func() time.Time) error {
	if err := ctx.Err(); err != nil {
		return modelError(err)
	}
	if p.CurrentKey == nil || !sameKey(key, p.CurrentKey()) || key.OriginalCallKey == "" ||
		key.ConversationID == "" || key.TurnID == "" || key.RequestID == "" {
		return ErrStale
	}
	if !now().Before(key.Deadline) {
		return ErrTimeout
	}
	return nil
}

func sameKey(a, b Key) bool {
	if !a.Deadline.Equal(b.Deadline) {
		return false
	}
	a.Deadline, b.Deadline = time.Time{}, time.Time{}
	return a == b
}

func modelError(err error) ParseFailure {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, ErrTimeout):
		return ErrTimeout
	case errors.Is(err, context.Canceled), errors.Is(err, ErrCanceled):
		return ErrCanceled
	case errors.Is(err, ErrInvalidOutput):
		return ErrInvalidOutput
	case errors.Is(err, ErrNotPermitted):
		return ErrNotPermitted
	default:
		return ErrUnavailable
	}
}
