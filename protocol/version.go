package protocol

// Version is the wire protocol version. It is additive: clients must ignore
// unknown message types and payload fields instead of failing the session.
const Version = "1"

// Capability identifiers reported by hosts and runtime adapters.
const (
	CapabilityAttach     = "attach"
	CapabilityResume     = "resume"
	CapabilityStreaming  = "streaming"
	CapabilityImages     = "images"
	CapabilityApprovals  = "approvals"
	CapabilityInterrupt  = "interrupt"
	CapabilityHistory    = "history"
	CapabilitySessionNew = "session.new"
)
