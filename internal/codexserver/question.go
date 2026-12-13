package codexserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coder/websocket/wsjson"
)

const questionMethod = "item/tool/requestUserInput"

type QuestionOption struct {
	Label, Description string
}

// Question is the display form of a live Plan question. Its private request
// is bound to the connection that joined the question.
type Question struct {
	Header, Text string
	Options      []QuestionOption

	request *questionRequest
}

func (q Question) Fingerprint() string {
	if q.request == nil {
		return ""
	}
	return q.request.fingerprint
}

type questionRequest struct {
	id          requestID
	questionID  string
	itemID      string
	fingerprint string
	header      string
	text        string
	options     []QuestionOption
	labels      []string
}

type requestID struct {
	raw json.RawMessage
	key string
}

type questionJoin struct {
	turn      string
	request   *questionRequest
	invalid   bool
	attempted bool
}

// Codex 0.177.4 replayed Plan questions during an explicit resume on its
// managed control socket, using the standard initialize handshake.
func supportsQuestions(userAgent string) bool {
	version, ok := stableVersion(userAgent)
	return ok && (version[0] > 0 || version[1] > 177 || version[1] == 177 && version[2] >= 4)
}

func (c *Client) SupportsQuestions() bool { return c.questionsSupported }

// Question explicitly joins the already verified live thread for one Plan
// question. The caller must first verify the current status and active turn.
// Use a short-lived connection for this operation.
func (c *Client) Question(ctx context.Context, turn string) (Question, error) {
	if !c.SupportsQuestions() || c.question != nil || !validQuestionID(turn) || ctx.Err() != nil {
		return Question{}, ErrUnavailable
	}
	join := &questionJoin{turn: turn}
	c.question = join
	var result struct {
		Thread            serverThread
		CollaborationMode struct{ Mode string }
	}
	params := map[string]any{"threadId": c.target.Thread, "excludeTurns": true}
	if err := c.call(ctx, "thread/resume", params, &result); err != nil ||
		result.CollaborationMode.Mode != "plan" || !c.matchesThread(result.Thread) || !inputOnly(result.Thread.Status) {
		return Question{}, ErrUnavailable
	}
	for join.request == nil && !join.invalid {
		if _, err := c.read(ctx); err != nil {
			return Question{}, ErrUnavailable
		}
	}
	if !c.verifyQuestion(ctx) {
		return Question{}, ErrUnavailable
	}
	req := join.request
	return Question{Header: req.header, Text: req.text, Options: slices.Clone(req.options), request: req}, nil
}

// Answer sends one offered choice to the same request on the same
// connection. A matching resolution confirms closure. Either subscriber
// can have supplied the answer that reached the model.
func (c *Client) Answer(ctx context.Context, q Question, index int, verifyPane func() bool) error {
	join := c.question
	req := q.request
	if join == nil || req == nil || join.request != req || join.attempted ||
		index < 0 || index >= len(req.labels) ||
		q.Header != req.header || q.Text != req.text || !slices.Equal(q.Options, req.options) ||
		!c.verifyQuestion(ctx) || verifyPane == nil || !verifyPane() || ctx.Err() != nil {
		return ErrUnavailable
	}
	join.attempted = true
	type selection struct {
		Answers []string `json:"answers"`
	}
	type answerResult struct {
		Answers map[string]selection `json:"answers"`
	}
	response := struct {
		ID     json.RawMessage `json:"id"`
		Result answerResult    `json:"result"`
	}{
		ID:     req.id.raw,
		Result: answerResult{Answers: map[string]selection{req.questionID: {Answers: []string{req.labels[index]}}}},
	}
	if err := wsjson.Write(ctx, c.conn, response); err != nil {
		return ErrUncertain
	}
	for {
		msg, err := c.read(ctx)
		if err != nil {
			return ErrUncertain
		}
		if c.resolutionID(msg) == req.id.key {
			return nil
		}
	}
}

// Passive reads serve as barriers for the notifications queued on this
// connection. The owner can still answer after the last read. Codex
// discards a response for a request that has already closed.
func (c *Client) verifyQuestion(ctx context.Context) bool {
	join := c.question
	if join.invalid || join.request == nil || ctx.Err() != nil {
		return false
	}
	thread, err := c.readThread(ctx)
	if err != nil || join.invalid || !inputOnly(thread.Status) {
		join.invalid = true
		return false
	}
	turn, err := c.ActiveTurn(ctx)
	if err != nil || turn != join.turn || ctx.Err() != nil {
		join.invalid = true
	}
	return !join.invalid
}

func inputOnly(status serverThreadStatus) bool {
	var flags []string
	return status.Type == "active" && json.Unmarshal(status.ActiveFlags, &flags) == nil &&
		len(flags) == 1 && flags[0] == "waitingOnUserInput"
}

func (c *Client) observeQuestion(msg rpcMessage) {
	join := c.question
	if join.invalid || join.attempted {
		return
	}
	envelope := uniqueFields(msg.raw)
	method := readString(envelope["method"])
	if method == "" {
		join.invalid = true
		return
	}
	if len(msg.ID) != 0 {
		if method != questionMethod || join.request != nil {
			join.invalid = true
			return
		}
		params := uniqueFields(envelope["params"])
		join.request = decodeQuestion(msg, envelope, params, c.target.Thread, join.turn)
		join.invalid = join.request == nil
		return
	}
	switch method {
	case questionMethod, "serverRequest/resolved", "turn/completed", "thread/closed", "thread/archived",
		"thread/deleted", "thread/reverted", "thread/settings/updated", "turn/started", "thread/status/changed", "item/completed":
	default:
		return
	}
	params := uniqueFields(envelope["params"])
	if thread := readString(params["threadId"]); thread != c.target.Thread {
		join.invalid = thread == ""
		return
	}
	switch method {
	case questionMethod, "serverRequest/resolved", "turn/completed", "thread/closed", "thread/archived",
		"thread/deleted", "thread/reverted", "thread/settings/updated":
		join.invalid = true
	case "turn/started":
		turn := uniqueFields(params["turn"])
		join.invalid = readString(turn["id"]) != join.turn || readString(turn["status"]) != "inProgress"
	case "thread/status/changed":
		status := uniqueFields(params["status"])
		join.invalid = !inputOnly(serverThreadStatus{Type: readString(status["type"]), ActiveFlags: status["activeFlags"]})
	case "item/completed":
		item := readString(uniqueFields(params["item"])["id"])
		join.invalid = item == "" || join.request != nil && item == join.request.itemID
	}
}

func (c *Client) resolutionID(msg rpcMessage) string {
	// Codex adds notification metadata such as emittedAtMs. Only a
	// notification can confirm closure, never a request or a response.
	if len(msg.ID) != 0 || len(msg.Result) != 0 || len(msg.Error) != 0 || string(msg.Method) != `"serverRequest/resolved"` {
		return ""
	}
	envelope := uniqueFields(msg.raw)
	params := uniqueFields(envelope["params"])
	if readString(envelope["method"]) != "serverRequest/resolved" || !hasFields(params, "threadId", "requestId") ||
		readString(params["threadId"]) != c.target.Thread {
		return ""
	}
	return parseRequestID(params["requestId"]).key
}

func decodeQuestion(msg rpcMessage, envelope, params map[string]json.RawMessage, thread, turn string) *questionRequest {
	if len(msg.raw) > 32<<10 {
		return nil
	}
	if !hasFields(envelope, "id", "method", "params") {
		return nil
	}
	id := parseRequestID(envelope["id"])
	item := readString(params["itemId"])
	if id.key == "" || readString(params["threadId"]) != thread ||
		readString(params["turnId"]) != turn || !validQuestionID(item) || string(params["isBlocking"]) != "true" {
		return nil
	}
	if timeout, ok := params["autoResolutionMs"]; ok {
		if string(timeout) != "null" {
			return nil
		}
		delete(params, "autoResolutionMs")
	}
	if !hasFields(params, "threadId", "turnId", "itemId", "questions", "isBlocking") {
		return nil
	}
	var questions []json.RawMessage
	if json.Unmarshal(params["questions"], &questions) != nil || len(questions) != 1 {
		return nil
	}
	fields := uniqueFields(questions[0])
	q := &questionRequest{id: id, itemID: item, questionID: readString(fields["id"])}
	other := string(fields["isOther"])
	if !hasFields(fields, "id", "header", "question", "isSecret", "isOther", "options") ||
		!validQuestionID(q.questionID) || string(fields["isSecret"]) != "false" || (other != "false" && other != "true") {
		return nil
	}
	q.header, _ = questionText(fields["header"], 256)
	q.text, _ = questionText(fields["question"], 4096)
	var options []json.RawMessage
	if q.header == "" || q.text == "" || json.Unmarshal(fields["options"], &options) != nil ||
		len(options) < 1 || len(options) > 8 {
		return nil
	}
	seen := make(map[string]bool, len(options))
	for _, option := range options {
		values := uniqueFields(option)
		if !hasFields(values, "label", "description") {
			return nil
		}
		label, _ := questionText(values["label"], 256)
		description, valid := questionText(values["description"], 1024)
		if label == "" || !valid || seen[label] {
			return nil
		}
		seen[label] = true
		q.options = append(q.options, QuestionOption{Label: label, Description: description})
		q.labels = append(q.labels, readString(values["label"]))
	}
	// encoding/json sorts object keys. Arrays retain the offered order.
	var payload any
	if json.Unmarshal(msg.Params, &payload) != nil {
		return nil
	}
	canonical, err := json.Marshal([3]any{questionMethod, json.RawMessage(id.key), payload})
	if err != nil {
		return nil
	}
	fingerprint := sha256.Sum256(canonical)
	q.fingerprint = hex.EncodeToString(fingerprint[:])
	return q
}

// Decode only exact field names and reject duplicates before interpreting
// security-sensitive request and receipt objects.
func uniqueFields(raw json.RawMessage) map[string]json.RawMessage {
	if !utf8.Valid(raw) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return nil
	}
	fields := make(map[string]json.RawMessage)
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok || fields[key] != nil {
			return nil
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil
		}
		fields[key] = value
	}
	return fields
}

func hasFields(fields map[string]json.RawMessage, keys ...string) bool {
	if len(fields) != len(keys) {
		return false
	}
	for _, key := range keys {
		if fields[key] == nil {
			return false
		}
	}
	return true
}

func parseRequestID(raw json.RawMessage) requestID {
	if len(raw) == 0 {
		return requestID{}
	}
	if raw[0] == '"' {
		value := readString(raw)
		if !validQuestionID(value) {
			return requestID{}
		}
		key, _ := json.Marshal(value)
		return requestID{raw: raw, key: string(key)}
	}
	value, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		return requestID{}
	}
	return requestID{raw: raw, key: strconv.FormatInt(value, 10)}
}

func readString(raw json.RawMessage) string {
	var value string
	_ = json.Unmarshal(raw, &value)
	return value
}

func validQuestionID(value string) bool {
	return len(value) > 0 && len(value) <= 256 && value == strings.TrimSpace(value) &&
		strings.IndexFunc(value, func(r rune) bool {
			return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError
		}) == -1
}

func questionText(raw json.RawMessage, limit int) (string, bool) {
	var value *string
	if json.Unmarshal(raw, &value) != nil || value == nil || len(*value) > limit || strings.IndexFunc(*value, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' ||
			unicode.Is(unicode.Cf, r) || r == utf8.RuneError
	}) >= 0 {
		return "", false
	}
	return strings.Join(strings.Fields(*value), " "), true
}
