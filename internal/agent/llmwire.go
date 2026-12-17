package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"sync"
)

type turnWireKey struct{}

type turnWire struct {
	mu                   sync.Mutex
	byIndex              map[int]json.RawMessage
	lastNativeFinish     string
	lastReasoningDetails json.RawMessage
}

func newTurnWire() *turnWire {
	return &turnWire{byIndex: make(map[int]json.RawMessage)}
}

func withTurnWire(ctx context.Context, w *turnWire) context.Context {
	return context.WithValue(ctx, turnWireKey{}, w)
}

func turnWireFrom(ctx context.Context) *turnWire {
	w, _ := ctx.Value(turnWireKey{}).(*turnWire)
	return w
}

func (w *turnWire) saveReasoningDetails(idx int, raw json.RawMessage) {
	if w == nil || len(raw) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.byIndex[idx] = slices.Clone(raw)
}

func (w *turnWire) snapshotByIndex() map[int]json.RawMessage {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.byIndex) == 0 {
		return nil
	}
	return maps.Clone(w.byIndex)
}

func (w *turnWire) capture(nativeFinish string, details json.RawMessage) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastNativeFinish = nativeFinish
	w.lastReasoningDetails = slices.Clone(details)
}

func (w *turnWire) take() (string, json.RawMessage) {
	if w == nil {
		return "", nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	native := w.lastNativeFinish
	details := w.lastReasoningDetails
	w.lastNativeFinish = ""
	w.lastReasoningDetails = nil
	return native, details
}

type reasoningTransport struct {
	base http.RoundTripper
}

func NewReasoningTransport(base http.RoundTripper) http.RoundTripper {
	return &reasoningTransport{base: base}
}

func (t *reasoningTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	wire := turnWireFrom(req.Context())
	if wire == nil {
		return base.RoundTrip(req)
	}
	outReq, err := injectReasoningDetails(req, wire.snapshotByIndex())
	if err != nil {
		return nil, err
	}
	resp, err := base.RoundTrip(outReq)
	if err != nil || resp == nil || resp.StatusCode != http.StatusOK || resp.Body == nil {
		return resp, err
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	captureWireResponse(wire, body)
	return resp, nil
}

func injectReasoningDetails(req *http.Request, saved map[int]json.RawMessage) (*http.Request, error) {
	if len(saved) == 0 || req.Body == nil {
		return req, nil
	}
	raw, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}
	patched := patchMessagesJSON(raw, saved)
	clone := req.Clone(req.Context())
	clone.Body = io.NopCloser(bytes.NewReader(patched))
	clone.ContentLength = int64(len(patched))
	clone.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(patched)), nil
	}
	return clone, nil
}

func patchMessagesJSON(raw []byte, saved map[int]json.RawMessage) []byte {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return raw
	}
	msgsRaw, ok := root["messages"]
	if !ok {
		return raw
	}
	var msgs []json.RawMessage
	if err := json.Unmarshal(msgsRaw, &msgs); err != nil {
		return raw
	}
	changed := false
	for idx, details := range saved {
		if idx < 0 || idx >= len(msgs) {
			continue
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(msgs[idx], &m); err != nil {
			continue
		}
		var role string
		if err := json.Unmarshal(m["role"], &role); err != nil || role != "assistant" {
			continue
		}
		m["reasoning_details"] = details
		encoded, err := json.Marshal(m)
		if err != nil {
			continue
		}
		msgs[idx] = encoded
		changed = true
	}
	if !changed {
		return raw
	}
	encodedMsgs, err := json.Marshal(msgs)
	if err != nil {
		return raw
	}
	root["messages"] = encodedMsgs
	out, err := json.Marshal(root)
	if err != nil {
		return raw
	}
	return out
}

type wireChoice struct {
	NativeFinishReason string `json:"native_finish_reason"`
	Message            struct {
		ReasoningDetails json.RawMessage `json:"reasoning_details"`
	} `json:"message"`
}

type wireResponse struct {
	Choices []wireChoice `json:"choices"`
}

func captureWireResponse(wire *turnWire, body []byte) {
	var parsed wireResponse
	if err := json.Unmarshal(body, &parsed); err != nil || len(parsed.Choices) == 0 {
		return
	}
	c := parsed.Choices[0]
	details := bytes.TrimSpace(c.Message.ReasoningDetails)
	if len(details) == 0 || bytes.Equal(details, []byte("null")) || bytes.Equal(details, []byte("[]")) {
		details = nil
	}
	wire.capture(c.NativeFinishReason, details)
}
