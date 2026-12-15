package chat

import (
	"errors"
	"strings"
	"testing"

	"wakilmesh/internal/protocol"
)

func TestParseOpenStrict(t *testing.T) {
	open, err := ParseOpen([]byte(`{"topic":"PrintFlow pricing","purpose":"verify the 9 formulas","task_id":"task-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if open.Topic != "PrintFlow pricing" || open.Purpose != "verify the 9 formulas" || open.TaskID != "task-1" {
		t.Fatalf("open = %+v", open)
	}
	// task_id is optional.
	if _, err := ParseOpen([]byte(`{"topic":"t","purpose":"p"}`)); err != nil {
		t.Fatalf("open without task_id not accepted: %v", err)
	}
	for name, payload := range map[string]string{
		"missing topic":    `{"purpose":"p"}`,
		"blank topic":      `{"topic":"  ","purpose":"p"}`,
		"missing purpose":  `{"topic":"t"}`,
		"unknown field":    `{"topic":"t","purpose":"p","chat_id":"x"}`,
		"trailing data":    `{"topic":"t","purpose":"p"} {}`,
		"oversize topic":   `{"topic":"` + strings.Repeat("x", MaxTopicBytes+1) + `","purpose":"p"}`,
		"oversize purpose": `{"topic":"t","purpose":"` + strings.Repeat("x", MaxPurposeBytes+1) + `"}`,
		"bad task id":      `{"topic":"t","purpose":"p","task_id":"has space"}`,
		"not json":         `open a chat please`,
	} {
		if _, err := ParseOpen([]byte(payload)); err == nil {
			t.Errorf("%s accepted", name)
		} else if !errors.Is(err, ErrInvalidPayload) {
			t.Errorf("%s err = %v, want ErrInvalidPayload", name, err)
		}
	}
}

func TestParseOpenedStrict(t *testing.T) {
	opened, err := ParseOpened([]byte(`{"topic":"t","chat_title":"t","chat_id":"chat-9","task_id":"task-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if opened.ChatTitle != "t" || opened.ChatID != "chat-9" {
		t.Fatalf("opened = %+v", opened)
	}
	// Title/id are reported when the surface exposes them; a bare
	// topic echo is still a valid opened report.
	if _, err := ParseOpened([]byte(`{"topic":"t"}`)); err != nil {
		t.Fatalf("opened without title/id not accepted: %v", err)
	}
	for name, payload := range map[string]string{
		"missing topic":  `{"chat_title":"t"}`,
		"unknown field":  `{"topic":"t","reason":"x"}`,
		"oversize title": `{"topic":"t","chat_title":"` + strings.Repeat("x", MaxChatTitleBytes+1) + `"}`,
		"oversize id":    `{"topic":"t","chat_id":"` + strings.Repeat("x", MaxChatIDBytes+1) + `"}`,
		"control in id":  `{"topic":"t","chat_id":"a\nb"}`,
		"trailing data":  `{"topic":"t"} []`,
	} {
		if _, err := ParseOpened([]byte(payload)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestParseUnavailableStrict(t *testing.T) {
	unavailable, err := ParseUnavailable([]byte(
		`{"topic":"t","reason_code":"no_side_chat_tool","detail":"wake turn has no chat tool; working here, owner asked to open the chat"}`))
	if err != nil {
		t.Fatal(err)
	}
	if unavailable.ReasonCode != ReasonNoSideChatTool {
		t.Fatalf("unavailable = %+v", unavailable)
	}
	for name, payload := range map[string]string{
		"missing topic":  `{"reason_code":"no_side_chat_tool"}`,
		"missing reason": `{"topic":"t"}`,
		"unknown reason": `{"topic":"t","reason_code":"busy"}`,
		"unknown field":  `{"topic":"t","reason_code":"other","chat_id":"x"}`,
		"oversize detail": `{"topic":"t","reason_code":"other","detail":"` +
			strings.Repeat("x", MaxDetailBytes+1) + `"}`,
	} {
		if _, err := ParseUnavailable([]byte(payload)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestValidatePayloadDispatch(t *testing.T) {
	if err := ValidatePayload(protocol.MessageChatOpen, []byte(`{"topic":"t","purpose":"p"}`)); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePayload(protocol.MessageChatOpened, []byte(`{"topic":"t"}`)); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePayload(protocol.MessageChatUnavailable,
		[]byte(`{"topic":"t","reason_code":"owner_must_open"}`)); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePayload(protocol.MessageChatOpen, []byte(`{"topic":"t"}`)); err == nil {
		t.Fatal("malformed chat.open passed ValidatePayload")
	}
	// Other types belong to their own schemas.
	if err := ValidatePayload(protocol.MessageEscalate, []byte(`{"kind":"x"}`)); err != nil {
		t.Fatalf("non-chat type not accepted: %v", err)
	}
}
