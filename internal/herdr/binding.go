package herdr

import (
	"encoding/json"

	"github.com/uuta/sushisoup/internal/pyjson"
)

type SessionIdentity struct {
	Session     string `json:"session"`
	WorkspaceID string `json:"workspace_id"`
	PaneID      string `json:"pane_id"`
	AgentName   string `json:"agent_name"`
	TerminalID  string `json:"terminal_id"`
}

func (id SessionIdentity) protocolObject() *pyjson.Object {
	return pyjson.O("session", id.Session, "workspace_id", id.WorkspaceID,
		"pane_id", id.PaneID, "agent_name", id.AgentName, "terminal_id", id.TerminalID)
}

func sessionIdentity(o *pyjson.Object) SessionIdentity {
	return SessionIdentity{pyjson.Str(o.Get("session")), pyjson.Str(o.Get("workspace_id")), pyjson.Str(o.Get("pane_id")), pyjson.Str(o.Get("agent_name")), pyjson.Str(o.Get("terminal_id"))}
}

// Binding represents the nullable identity columns on an agent run.
type Binding struct {
	Session     *string `json:"herdr_session"`
	WorkspaceID *string `json:"herdr_workspace_id"`
	PaneID      *string `json:"herdr_pane_id"`
	AgentName   *string `json:"herdr_agent_name"`
	TerminalID  *string `json:"herdr_terminal_id"`
}

func (b Binding) Bound() bool {
	for _, field := range []*string{b.Session, b.WorkspaceID, b.PaneID, b.AgentName, b.TerminalID} {
		if field != nil && *field != "" {
			return true
		}
	}
	return false
}

func (b Binding) Identity() (SessionIdentity, error) {
	for _, field := range []*string{b.Session, b.WorkspaceID, b.PaneID, b.AgentName, b.TerminalID} {
		if field == nil || *field == "" {
			return SessionIdentity{}, incompleteIdentity()
		}
	}
	id := SessionIdentity{*b.Session, *b.WorkspaceID, *b.PaneID, *b.AgentName, *b.TerminalID}
	_, err := protocolIdentity(id.protocolObject())
	return id, err
}

func incompleteIdentity() error {
	return Failure(ClassLegacyIdentity, "Legacy run has incomplete Herdr identity; terminal delivery is disabled. Finish/inspect its existing Engineer manually; do not adopt or rewrite the row. DB/GitHub merge reconciliation remains available.", nil)
}

// Delivery holds the known gateway evidence fields. The raw values are Herdr
// response documents and are retained verbatim for the delivery audit.
type Delivery struct {
	InspectionBlocker string `json:"inspection_blocker"`
	SessionID         string `json:"-"`
	// Payload is the gateway evidence document, including unknown keys.
	// Herdr evidence can contain Python-compatible non-finite tokens.
	Payload []byte `json:"-"`
}

func DeliveryEvidence(o *pyjson.Object) (Delivery, error) {
	raw, err := pyjson.EncodeEvidence(o, pyjson.Unicode)
	blocker, _ := o.Get("inspection_blocker").(string)
	sessionID, _ := o.Get("session_id").(string)
	return Delivery{InspectionBlocker: blocker, SessionID: sessionID, Payload: raw}, err
}

func (g *Gateway) ObserveBoundSession(id SessionIdentity) (string, error) {
	return g.ObserveSession(id.protocolObject())
}

func (g *Gateway) PrepareBoundEnvironment(id SessionIdentity, runner, machine, config string) error {
	return g.PrepareEnvironment(id.protocolObject(), runner, machine, config)
}

func (g *Gateway) StartBound(id SessionIdentity, argv []string) error {
	return g.Start(id.protocolObject(), argv)
}

func (g *Gateway) DeliverBound(id SessionIdentity, prompt string) (Delivery, error) {
	evidence, err := g.deliver(id.protocolObject(), prompt)
	if err != nil {
		return Delivery{}, err
	}
	return DeliveryEvidence(evidence)
}

// AuditIdentity retains nulls for incomplete historical bindings.
type AuditIdentity struct {
	Session     *string `json:"session"`
	WorkspaceID *string `json:"workspace_id"`
	PaneID      *string `json:"pane_id"`
	AgentName   *string `json:"agent_name"`
	TerminalID  *string `json:"terminal_id"`
}

func (b Binding) AuditIdentity() json.RawMessage {
	raw, _ := json.Marshal(b.Audit())
	return raw
}

func (b Binding) Audit() AuditIdentity {
	return AuditIdentity{b.Session, b.WorkspaceID, b.PaneID, b.AgentName, b.TerminalID}
}

func (a AuditIdentity) Matches(id SessionIdentity) bool {
	return a.Session != nil && *a.Session == id.Session &&
		a.WorkspaceID != nil && *a.WorkspaceID == id.WorkspaceID &&
		a.PaneID != nil && *a.PaneID == id.PaneID &&
		a.AgentName != nil && *a.AgentName == id.AgentName &&
		a.TerminalID != nil && *a.TerminalID == id.TerminalID
}

type WorkspaceSnapshot struct {
	document *pyjson.Object
}

func (g *Gateway) WorkspaceSnapshot() (*WorkspaceSnapshot, error) {
	document, err := g.snapshot()
	if err != nil {
		return nil, err
	}
	return &WorkspaceSnapshot{document: document}, nil
}

func (g *Gateway) CloseBoundWorkspace(id SessionIdentity, path string, snapshot *WorkspaceSnapshot) (string, string, error) {
	return g.closeWorkspace(id.protocolObject(), path, snapshot.document)
}
