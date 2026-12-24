package model

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/textproto"
	"strings"
	"time"
	"unicode/utf8"
)

const maxTextBytes = 16 << 10

func (c *Client) Generate(ctx context.Context, in Request, publish Publish) (Result, error) {
	input, err := c.Transcribe(ctx, in)
	if err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := publish("conversation.item.input_audio_transcription.completed", map[string]any{"text": input.Text}); err != nil {
		return Result{}, fail("asr", "publish_failed")
	}
	return c.Respond(ctx, in, input, publish)
}

func (c *Client) Transcribe(ctx context.Context, in Request) (Transcript, error) {
	r := Transcript{Metrics: map[string]any{}}
	if len(in.PCM) == 0 || len(in.PCM)%2 != 0 || len(in.PCM) > 60*32000 {
		return r, fail("asr", "invalid_pcm")
	}
	if err := ctx.Err(); err != nil {
		return r, err
	}
	// No audio leaves the session if any required stage is unconfigured.
	if c.configErr != nil {
		return r, c.configErr
	}
	text, err := c.recognize(ctx, in, r.Metrics)
	r.Text = text
	return r, err
}

func (c *Client) Respond(ctx context.Context, in Request, input Transcript, publish Publish) (Result, error) {
	return c.respond(ctx, in, input, "", publish)
}

func (c *Client) Speak(ctx context.Context, in Request, input Transcript, answer string, publish Publish) (Result, error) {
	if answer == "" {
		return Result{}, fail("tts", "empty_acknowledgment")
	}
	return c.respond(ctx, in, input, answer, publish)
}

func (c *Client) respond(ctx context.Context, in Request, input Transcript, answer string, publish Publish) (Result, error) {
	r := Result{Text: input.Text, Metrics: input.Metrics}
	if c.configErr != nil {
		return r, c.configErr
	}
	if r.Metrics == nil {
		r.Metrics = make(map[string]any)
	}
	emit := func(stage, kind string, fields map[string]any) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := publish(kind, fields); err != nil {
			return fail(stage, "publish_failed")
		}
		return nil
	}
	var markdown string
	var err error
	if answer == "" {
		answer, markdown, err = c.complete(ctx, in, input.Text, r.Metrics)
		if err != nil {
			return r, err
		}
	}
	r.Answer = answer
	if markdown != "" {
		if err := emit("llm", "response.board.display", map[string]any{"format": "markdown", "markdown": markdown}); err != nil {
			return r, err
		}
	}
	if err := emit("llm", "response.output_audio_transcript.delta", map[string]any{"delta": answer}); err != nil {
		return r, err
	}
	if in.Voice != "" && in.Voice != "alloy" {
		if in.desktop == nil {
			return r, fail("tts", "unknown_voice")
		}
		start := time.Now()
		audio, rate, e := in.desktop.speech(ctx, in.Voice, answer)
		if e != nil {
			if ctx.Err() == nil {
				c.observed("tts", "synthesis_failed")
			}
			return r, e
		}
		c.observed("tts", "verified")
		r.Audio = audio
		r.Metrics["tts_ms"], r.Metrics["native_rate"] = elapsedMS(start), rate
		r.Metrics["samples"], r.Metrics["voice"], r.Metrics["stage"] = len(audio)/2, in.Voice, "media"
		return r, nil
	}
	if in.desktop != nil {
		r.Metrics["voice"] = "alloy"
	}
	body, _ := json.Marshal(map[string]any{
		"model": c.stages["tts"].Model, "voice": "alloy", "speed": 1.0, "input": answer, "response_format": "wav",
	})
	err = c.request(ctx, "tts", "audio/speech", in.ID, "application/json", bytes.NewReader(body), r.Metrics, func(src io.Reader, _ time.Time) error {
		data, err := boundedBody(src, "tts", maxWAV)
		if err != nil {
			return err
		}
		audio, rate, err := unpackWAV(ctx, data)
		if err != nil {
			return err
		}
		r.Audio = audio
		r.Metrics["samples"] = len(audio) / 2
		r.Metrics["native_rate"] = rate
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	r.Metrics["stage"] = "media"
	return r, nil
}

func elapsedMS(start time.Time) float64 {
	return float64(time.Since(start).Round(10*time.Microsecond)) / float64(time.Millisecond)
}

// Only the read-only probe may retry. A successful HTTP status does not
// verify this route until its actual response has passed the stage decoder.
func (c *Client) request(ctx context.Context, stage, path, id, contentType string, body io.Reader, metrics map[string]any, decode func(io.Reader, time.Time) error) error {
	if err := c.before(ctx, stage); err != nil {
		return err
	}
	start := time.Now()
	resp, err := c.post(ctx, stage, path, id, contentType, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if stage == "llm" {
		media, _, parseErr := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if parseErr != nil || media != "text/event-stream" {
			err = fail(stage, "not_sse")
		}
	}
	if err == nil {
		err = decode(resp.Body, start)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			c.observed(stage, "timeout")
			return fail(stage, "timeout")
		}
		c.observed(stage, "failed")
		var local *failure
		if errors.As(err, &local) {
			return err
		}
		return fail(stage, "read_failed")
	}
	c.observed(stage, "verified")
	metrics[stage+"_http"] = resp.StatusCode
	metrics[stage+"_ms"] = elapsedMS(start)
	return nil
}

func boundedBody(src io.Reader, stage string, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(src, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fail(stage, "oversize")
	}
	return b, nil
}

func (c *Client) recognize(ctx context.Context, in Request, metrics map[string]any) (string, error) {
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	file, err := form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="turn.wav"`},
		"Content-Type":        {"audio/wav"},
	})
	if err != nil {
		return "", fail("asr", "invalid_form")
	}
	file.Write(inputWAV(in.PCM))
	form.WriteField("model", c.stages["asr"].Model)
	form.WriteField("language", "zh")
	form.WriteField("response_format", "json")
	form.Close()
	var reply struct{ Text string }
	err = c.request(ctx, "asr", "audio/transcriptions", in.ID, form.FormDataContentType(), &buf, metrics, func(src io.Reader, _ time.Time) error {
		data, err := boundedBody(src, "asr", 1<<20)
		if err != nil {
			return err
		}
		if !utf8.Valid(data) || json.Unmarshal(data, &reply) != nil {
			return fail("asr", "invalid_asr")
		}
		reply.Text = strings.TrimSpace(reply.Text)
		if reply.Text == "" {
			return fail("asr", "empty_asr")
		}
		if len(reply.Text) > maxTextBytes {
			return fail("asr", "oversize")
		}
		return nil
	})
	return reply.Text, err
}

func (c *Client) complete(ctx context.Context, in Request, text string, metrics map[string]any) (string, string, error) {
	messages := []Message{{Role: "system", Content: "用一句简洁普通话回答。不能执行操作，绝不声称动作已完成。"}}
	if in.desktop != nil {
		messages[0].Content += "你是语音助手小婷。需要自我介绍时使用这个名字，不要每轮重复问好。"
	}
	messages = append(messages, in.History...)
	messages = append(messages, Message{Role: "user", Content: text + "\n用一句不超过三十字的口语回答，不要列表或标题。"})
	payload := map[string]any{
		"model": c.stages["llm"].Model, "messages": messages, "stream": true, "temperature": 0, "max_tokens": 128,
		"reasoning_effort": "none", "chat_template_kwargs": map[string]bool{"enable_thinking": false},
	}
	if in.Board {
		messages[0].Content += "普通问答直接口述。用户需要展示表格、步骤或板书解释时，只调用一次 display_board，speech 给口述，markdown 给屏幕。"
		payload["max_tokens"] = 512
		payload["tools"] = []any{boardTool}
		payload["tool_choice"] = "auto"
	}
	body, _ := json.Marshal(payload)
	var answer, markdown string
	err := c.request(ctx, "llm", "chat/completions", in.ID, "application/json", bytes.NewReader(body), metrics, func(src io.Reader, start time.Time) error {
		var err error
		answer, markdown, err = readCompletion(src, in.Board, metrics, start)
		return err
	})
	return answer, markdown, err
}

type completionEvent struct {
	Error   json.RawMessage
	Choices []struct {
		Finish string `json:"finish_reason"`
		Delta  struct {
			Content string
			Tools   []toolDelta `json:"tool_calls"`
		}
	}
}

func readCompletion(src io.Reader, allowBoard bool, metrics map[string]any, start time.Time) (string, string, error) {
	answer, markdown, err := readCompletionText(src, allowBoard, metrics, start)
	if err != nil || markdown != "" {
		return answer, markdown, err
	}
	if end := strings.IndexAny(answer, "。！？\n"); end >= 0 {
		_, size := utf8.DecodeRuneInString(answer[end:])
		answer = answer[:end+size]
	}
	answer = strings.TrimSpace(strings.ReplaceAll(answer, "**", ""))
	if answer == "" {
		return "", "", fail("llm", "empty_answer")
	}
	return answer, "", nil
}

// Structured text and speech share one bounded SSE decoder. Only speech
// shortens the result to the first sentence.
func readCompletionText(src io.Reader, allowBoard bool, metrics map[string]any, start time.Time) (string, string, error) {
	var text strings.Builder
	var display boardCall
	finish, err := consumeSSE(src, metrics, start, func(chunk string) { text.WriteString(chunk) }, func(part toolDelta) error {
		if !allowBoard {
			return fail("llm", "not_negotiated")
		}
		return display.add(part)
	})
	if err != nil {
		return "", "", err
	}
	speech, markdown, err := display.result(finish)
	if err != nil || markdown != "" {
		return speech, markdown, err
	}
	answer := strings.TrimSpace(text.String())
	if answer == "" {
		return "", "", fail("llm", "empty_answer")
	}
	return answer, "", nil
}

func consumeSSE(src io.Reader, metrics map[string]any, start time.Time, onContent func(string), onTool func(toolDelta) error) (string, error) {
	var finish string
	var deltas, textBytes int
	stream := bufio.NewScanner(io.LimitReader(src, 2<<20))
	stream.Buffer(nil, 1<<20)
	for stream.Scan() {
		line, ok := strings.CutPrefix(stream.Text(), "data:")
		if !ok {
			continue
		}
		line = strings.TrimSpace(line)
		if line == "[DONE]" {
			metrics["deltas"] = deltas
			return finish, nil
		}
		var event completionEvent
		if !utf8.ValidString(line) || json.Unmarshal([]byte(line), &event) != nil || (event.Error != nil && string(event.Error) != "null") {
			return "", fail("llm", "sse_error")
		}
		if len(event.Choices) == 0 {
			continue
		}
		choice := event.Choices[0]
		if choice.Finish != "" {
			finish = choice.Finish
		}
		for _, part := range choice.Delta.Tools {
			if err := onTool(part); err != nil {
				return "", err
			}
		}
		if chunk := choice.Delta.Content; chunk != "" {
			if textBytes+len(chunk) > maxTextBytes {
				return "", fail("llm", "oversize")
			}
			if metrics["first_text_ms"] == nil && strings.TrimSpace(chunk) != "" {
				metrics["first_text_ms"] = elapsedMS(start)
			}
			deltas++
			textBytes += len(chunk)
			onContent(chunk)
		}
	}
	if err := stream.Err(); err != nil {
		return "", err
	}
	return "", fail("llm", "incomplete")
}
