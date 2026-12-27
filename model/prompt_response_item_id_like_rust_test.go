package model

import (
	"encoding/json"
	"testing"
)

func TestResponsesPromptCarriesAdmittedMessageIDLikeRust(t *testing.T) {
	const id = "msg_input_0195f4a6-2f7e-7c35-9f0b-1a2b3c4d5e6f"
	for _, tc := range []struct {
		name          string
		store         bool
		itemIDs       bool
		wantIDPresent bool
	}{
		{name: "store", store: true, wantIDPresent: true},
		{name: "ephemeral keeps admitted prefix", store: false, wantIDPresent: true},
		{name: "item_ids_enabled", store: false, itemIDs: true, wantIDPresent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := responsesInputItemsWithStore(&AgentRequest{
				Prompt:               "hello",
				PromptResponseItemID: id,
				Store:                tc.store,
				ItemIDsEnabled:       tc.itemIDs,
			}, nil)
			if len(items) != 1 {
				t.Fatalf("len(items) = %d, want 1", len(items))
			}
			raw, err := json.Marshal(items[0])
			if err != nil {
				t.Fatalf("marshal item: %v", err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("decode item: %v", err)
			}
			if tc.wantIDPresent && decoded["id"] != id {
				t.Fatalf("id = %v, want %s (item=%s)", decoded["id"], id, raw)
			}
			if decoded["role"] != "user" || decoded["type"] != "message" {
				t.Fatalf("item = %s", raw)
			}
		})
	}
}

func TestResponsesPromptWithoutIDKeepsLegacyShapeLikeRust(t *testing.T) {
	items := responsesInputItemsWithStore(&AgentRequest{Prompt: "hello", Store: true}, nil)
	if len(items) != 1 {
		t.Fatalf("len(items) = %d, want 1", len(items))
	}
	message, ok := items[0].(responsesInputMessage)
	if !ok {
		t.Fatalf("item type = %T, want responsesInputMessage", items[0])
	}
	if message.ID != "" {
		t.Fatalf("id = %q, want empty", message.ID)
	}
}
