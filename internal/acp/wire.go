// Package acp defines the ACP v1 JSON-RPC messages used by the gateway and shim.
package acp

import (
	"bytes"
	"encoding/json"
	"strconv"
)

const (
	MaxFrameSize = 1 << 20
	ClientHeader = "X-Mesh-ACP-Client"
	TurnHeader   = "X-Mesh-ACP-Turn"

	Initialize = "initialize"
	New        = "session/new"
	Load       = "session/load"
	Prompt     = "session/prompt"
	Cancel     = "session/cancel"
	Update     = "session/update"

	ParseError     = -32700
	InvalidRequest = -32600
	MethodNotFound = -32601
	InvalidParams  = -32602
	InternalError  = -32603
	AuthRequired   = -32000
)

type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func (r Request) Notification() bool { return len(r.ID) == 0 }

func (r Request) ValidID() bool {
	if r.Notification() {
		return true
	}
	_, ok := r.IDKey()
	return ok
}

// IDKey compares RPC IDs by value while keeping strings distinct from integers.
func (r Request) IDKey() (string, bool) {
	id := bytes.TrimSpace(r.ID)
	if len(id) == 0 {
		return "", false
	}
	switch id[0] {
	case '"':
		var value string
		err := json.Unmarshal(id, &value)
		return "s:" + value, err == nil
	default:
		var value int64
		err := json.Unmarshal(id, &value)
		return "n:" + strconv.FormatInt(value, 10), err == nil && id[0] != 'n'
	}
}

type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func Result(id json.RawMessage, result any) Message {
	return Message{JSONRPC: "2.0", ID: id, Result: result}
}

func Failure(id json.RawMessage, code int, message string) Message {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return Message{JSONRPC: "2.0", ID: id, Error: &RPCError{Code: code, Message: message}}
}

type SessionParams struct {
	SessionID string `json:"sessionId"`
}

type Text struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func TextUpdate(session, kind, value string) Message {
	return Message{JSONRPC: "2.0", Method: Update, Params: sessionUpdate{
		SessionID: session,
		Update:    textUpdate{Kind: kind, Content: Text{Type: "text", Text: value}},
	}}
}

type sessionUpdate struct {
	SessionID string     `json:"sessionId"`
	Update    textUpdate `json:"update"`
}

type textUpdate struct {
	Kind    string `json:"sessionUpdate"`
	Content Text   `json:"content"`
}
