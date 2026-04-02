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

func TestParseInvalidationTargets_ProfileCloudEvent(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"type": "vihi.user.follow.created",
		"data": map[string]any{
			"follower_id":  "follower-123",
			"following_id": "profile-456",
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	contentID, profileUserID := parseInvalidationTargets(payload)
	if contentID != "" {
		t.Fatalf("expected no content invalidation, got %q", contentID)
	}
	if profileUserID != "profile-456" {
		t.Fatalf("expected profile-456, got %q", profileUserID)
	}
}

func TestStreamForSubject_UserEvents(t *testing.T) {
	stream, err := streamForSubject("vihi.user.events.v1")
	if err != nil {
		t.Fatalf("streamForSubject returned error: %v", err)
	}
	if stream != "USER_CHAT_EVENTS" {
		t.Fatalf("expected USER_CHAT_EVENTS, got %q", stream)
	}
}

func TestStreamForSubject_UnknownSubject(t *testing.T) {
	if _, err := streamForSubject("vihi.unknown.events.v1"); err == nil {
		t.Fatal("expected unknown subject to return error")
	}
}
