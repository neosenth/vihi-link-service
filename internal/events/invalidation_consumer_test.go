package events

import (
	"encoding/json"
	"testing"
)

func TestParseInvalidationContentID_ContentCloudEvent(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"type": "content.archived",
		"data": map[string]any{
			"content_id": "content-123",
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	contentID, ok := parseInvalidationContentID(payload)
	if !ok {
		t.Fatal("expected content event invalidation")
	}
	if contentID != "content-123" {
		t.Fatalf("expected content-123, got %s", contentID)
	}
}

func TestParseInvalidationContentID_IgnoresUnknownContentEvent(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"type": "content.unknown",
		"data": map[string]any{
			"content_id": "content-123",
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	if _, ok := parseInvalidationContentID(payload); ok {
		t.Fatal("expected unknown content event to be ignored")
	}
}
