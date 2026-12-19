package cloudclient

import (
	"context"
	"errors"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
)

const threadServiceForkMethod = "/oaiproto.codex_app_server_backend.ThreadService/Fork"

// forkSourceListingScope is the Cloud listing scope that marks a conversation
// attached to its source conversation (Rust fork::FORK_SOURCE).
const forkSourceListingScope = 2

// forkAllocatedListingScope is the ordinary listing scope a newly forked
// conversation reports (Rust fork_thread accepts None or Some(1)).
const forkAllocatedListingScope = 1

// ForkThread allocates a Cloud fork without changing the foreground
// attachment (Rust #69107). Cloud inherits the source configuration and picks
// the child's environment, so the request only defers computer startup.
func (c *Client) ForkThread(ctx context.Context, threadID string, lastTurnID *string) (string, error) {
	if strings.TrimSpace(threadID) == "" ||
		(lastTurnID != nil && strings.TrimSpace(*lastTurnID) == "") {
		return "", &MutationError{Kind: MutationInvalidRequest}
	}
	if c == nil || c.conn == nil {
		return "", &MutationError{Kind: MutationOutcomeUnknown, Err: ErrClientBuild}
	}
	requestCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var response rawMessage
	if err := c.conn.Invoke(requestCtx, threadServiceForkMethod, rawMessage(encodeForkRequest(threadID, lastTurnID)), &response); err != nil {
		return "", classifyArchiveError(&MutationError{Kind: MutationOutcomeUnknown, Err: mapCallError(requestCtx, err)}, threadID)
	}
	// A malformed acknowledgement cannot establish that it is safe to fork again.
	child, ok := decodeForkThreadID(response, threadID)
	if !ok {
		return "", &MutationError{Kind: MutationOutcomeUnknown, Err: ErrInvalidResponse}
	}
	return child, nil
}

// encodeForkRequest builds ThreadService.Fork's request: the source thread, the
// optional inclusive last turn, and the deferred_executor feature flag.
func encodeForkRequest(threadID string, lastTurnID *string) []byte {
	out := protowire.AppendTag(nil, 1, protowire.BytesType)
	out = protowire.AppendString(out, threadID)
	if lastTurnID != nil {
		out = protowire.AppendTag(out, 2, protowire.BytesType)
		out = protowire.AppendString(out, *lastTurnID)
	}
	entry := protowire.AppendTag(nil, 1, protowire.BytesType)
	entry = protowire.AppendString(entry, "deferred_executor")
	entry = protowire.AppendTag(entry, 2, protowire.VarintType)
	entry = protowire.AppendVarint(entry, 1)
	features := protowire.AppendTag(nil, 1, protowire.BytesType)
	features = protowire.AppendBytes(features, entry)
	config := protowire.AppendTag(nil, 21, protowire.BytesType)
	config = protowire.AppendBytes(config, features)
	out = protowire.AppendTag(out, 6, protowire.BytesType)
	return protowire.AppendBytes(out, config)
}

// classifyArchiveError turns an archived-source rejection into
// MutationThreadArchived (Rust cloud-client activation::classify_archive_error).
func classifyArchiveError(err error, threadID string) error {
	var mutationErr *MutationError
	if !errors.As(err, &mutationErr) || mutationErr == nil || mutationErr.Kind != MutationOutcomeUnknown {
		return err
	}
	var rpcErr *RpcError
	if !errors.As(mutationErr.Err, &rpcErr) || rpcErr == nil {
		return err
	}
	errorType, archivedThreadID, ok := decodeProtocolErrorData(rpcErr.Status.Details)
	if !ok || errorType != "thread_archived" || archivedThreadID != threadID {
		return err
	}
	return &MutationError{Kind: MutationThreadArchived, ThreadID: threadID}
}

// decodeProtocolErrorData reads ProtocolError.data (tag 2), a protobuf Value
// holding the structured errorType and threadId strings.
func decodeProtocolErrorData(details []byte) (string, string, bool) {
	fields, err := parseWireFields(details)
	if err != nil {
		return "", "", false
	}
	data, ok := fieldBytes(fields, 2)
	if !ok {
		return "", "", false
	}
	values, err := parseWireFields(data)
	if err != nil {
		return "", "", false
	}
	structure, ok := fieldBytes(values, 5)
	if !ok {
		return "", "", false
	}
	entries, err := parseWireFields(structure)
	if err != nil {
		return "", "", false
	}
	decoded := map[string]string{}
	for _, entry := range entries {
		if entry.number != 1 || entry.typ != protowire.BytesType {
			continue
		}
		entryFields, err := parseWireFields(entry.bytes)
		if err != nil {
			return "", "", false
		}
		key, err := fieldString(entryFields, 1)
		if err != nil || key == nil {
			continue
		}
		valueBytes, ok := fieldBytes(entryFields, 2)
		if !ok {
			continue
		}
		valueFields, err := parseWireFields(valueBytes)
		if err != nil {
			return "", "", false
		}
		text, err := fieldString(valueFields, 3)
		if err != nil {
			return "", "", false
		}
		if text != nil {
			decoded[*key] = *text
		}
	}
	errorType, hasType := decoded["errorType"]
	threadID, hasThread := decoded["threadId"]
	return errorType, threadID, hasType && hasThread
}

// decodeForkThreadID validates the ForkResponse thread as an independent child
// of threadID (Rust fork_thread): the source matches, the child is not
// ephemeral or attached back to its source, and its ID is new.
func decodeForkThreadID(response []byte, threadID string) (string, bool) {
	fields, err := parseWireFields(response)
	if err != nil {
		return "", false
	}
	rawThread, ok := fieldBytes(fields, 2)
	if !ok {
		return "", false
	}
	threadFields, err := parseWireFields(rawThread)
	if err != nil {
		return "", false
	}
	forkedFrom, err := fieldString(threadFields, 11)
	if err != nil || forkedFrom == nil || *forkedFrom != threadID {
		return "", false
	}
	ephemeral, err := fieldBool(threadFields, 9)
	if err != nil || (ephemeral != nil && *ephemeral) {
		return "", false
	}
	scope, err := fieldInt64(threadFields, 34)
	if err != nil || (scope != nil && *scope != forkAllocatedListingScope) {
		return "", false
	}
	childID, err := fieldString(threadFields, 14)
	if err != nil || childID == nil || strings.TrimSpace(*childID) == "" || *childID == threadID {
		return "", false
	}
	return *childID, true
}
