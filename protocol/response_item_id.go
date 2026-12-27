package protocol

import "strings"

// AdmittedUserInputIDPrefix is the reserved namespace for physical user inputs
// admitted by the host (Rust #57538 ResponseItemId::for_admitted_user_input).
// Raw item ingestion must reject caller-supplied ids in this namespace.
const AdmittedUserInputIDPrefix = "msg_input_"

// AdmittedUserInputItemID builds the Responses item id for a host-admitted user
// input.
func AdmittedUserInputItemID(uuid string) string {
	return AdmittedUserInputIDPrefix + strings.TrimSpace(uuid)
}

// IsAdmittedUserInputItemID reports whether the id belongs to the reserved
// host-admitted user input namespace.
func IsAdmittedUserInputItemID(id string) bool {
	return strings.HasPrefix(strings.TrimSpace(id), AdmittedUserInputIDPrefix)
}

// UserMessageItemID maps a Responses user message id back to its turn item id.
// Admitted inputs use the bare admission UUID; all other ids are opaque and
// pass through unchanged (Rust #70194 ResponseItemId::user_message_item_id).
func UserMessageItemID(id string) string {
	trimmed := strings.TrimSpace(id)
	if suffix, ok := strings.CutPrefix(trimmed, AdmittedUserInputIDPrefix); ok {
		return suffix
	}
	return trimmed
}
