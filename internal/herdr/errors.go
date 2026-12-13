package herdr

import (
	"slices"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

const (
	ClassAgentBlocked         reviewprotocol.Class = "AgentBlocked"
	ClassAgentUnknown         reviewprotocol.Class = "AgentUnknown"
	ClassCreationAmbiguous    reviewprotocol.Class = "CreationAmbiguous"
	ClassDeliveryNotAttempted reviewprotocol.Class = "DeliveryNotAttempted"
	ClassDeliveryUncertain    reviewprotocol.Class = "DeliveryUncertain"
	ClassHerdrRejected        reviewprotocol.Class = "HerdrRejected"
	ClassHerdrTimeout         reviewprotocol.Class = "HerdrTimeout"
	ClassLegacyIdentity       reviewprotocol.Class = "LegacyIdentity"
	ClassMalformedJSON        reviewprotocol.Class = "MalformedJSON"
	ClassMissingAgent         reviewprotocol.Class = "MissingAgent"
	ClassReplacedAgent        reviewprotocol.Class = "ReplacedAgent"
	ClassServerAbsent         reviewprotocol.Class = "ServerAbsent"
	ClassStartNotAttempted    reviewprotocol.Class = "StartNotAttempted"
)

// Code identifies known Herdr failure codes. The transport can also supply arbitrary codes.
type Code string

const (
	CodeAgentBlocked      Code = "agent_blocked"
	CodeAgentNameNotFound Code = "agent_name_not_found"
	CodeAgentNotFound     Code = "agent_not_found"
	CodeAgentNotReady     Code = "agent_not_ready"
	CodeAgentNotRunning   Code = "agent_not_running"
	CodeAgentPaneBusy     Code = "agent_pane_busy"
	CodeAgentPaneNotFound Code = "agent_pane_not_found"
	CodeBlocked           Code = "blocked"
	CodeCreationAmbiguous Code = "creation_ambiguous"
	CodeDeliveryUncertain Code = "delivery_uncertain"
	CodeLegacyRun         Code = "legacy_run"
	CodeMalformedJSON     Code = "malformed_json"
	CodeMissingAgent      Code = "missing_agent"
	CodeNotAttempted      Code = "not_attempted"
	CodePaneNotFound      Code = "pane_not_found"
	CodeReplacedAgent     Code = "replaced_agent"
	CodeServerAbsent      Code = "server_absent"
	CodeServerNotRunning  Code = "server_not_running"
	CodeTimeout           Code = "timeout"
	CodeUnknown           Code = "unknown"
	CodeUnmanagedServer   Code = "unmanaged_server"
	CodeWorkspaceNotFound Code = "workspace_not_found"
)

type Error struct {
	Class, Code, Message string
	Evidence             *pyjson.Object
}

func (e *Error) Error() string { return e.Message }

func (e *Error) IsClass(classes ...reviewprotocol.Class) bool {
	return slices.Contains(classes, reviewprotocol.Class(e.Class))
}

func (e *Error) NotAttempted() bool { return !e.IsClass(ClassDeliveryUncertain) }

func Failure(class reviewprotocol.Class, message string, evidence *pyjson.Object) *Error {
	if evidence == nil {
		evidence = pyjson.O()
	}
	return &Error{string(class), string(failureCodes[class]), message, evidence}
}

var failureCodes = map[reviewprotocol.Class]Code{
	ClassAgentBlocked:         CodeBlocked,
	ClassAgentUnknown:         CodeUnknown,
	ClassCreationAmbiguous:    CodeCreationAmbiguous,
	ClassDeliveryNotAttempted: CodeNotAttempted,
	ClassDeliveryUncertain:    CodeDeliveryUncertain,
	ClassHerdrTimeout:         CodeTimeout,
	ClassLegacyIdentity:       CodeLegacyRun,
	ClassMalformedJSON:        CodeMalformedJSON,
	ClassMissingAgent:         CodeMissingAgent,
	ClassReplacedAgent:        CodeReplacedAgent,
	ClassServerAbsent:         CodeServerAbsent,
}

func rejected(class reviewprotocol.Class, code string, evidence *pyjson.Object) *Error {
	return &Error{string(class), code, "Herdr rejected terminal action: " + code, evidence}
}
