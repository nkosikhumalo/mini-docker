package main

import (
	"errors"
	"strings"
	"testing"
)

func TestPrepareAITurnMessagesMergesAndSkipsLocalOnly(t *testing.T) {
	history := []chatMessage{
		{role: "assistant", content: "Hi, I’m Docker AI."},
		{role: "user", content: "build frontend"},
		{role: "assistant", content: "Recommended build: frontend."},
		{role: "user", content: "yes"},
		{role: "assistant", content: "Okay, I’m starting the recommended local build now."},
		{role: "assistant", content: "Built and staged image frontend successfully."},
		{role: "user", content: "i want you to run an image"},
		{role: "assistant", content: "I couldn't complete that request: temporary error", localOnly: true},
		{role: "user", content: "just run the image bro"},
	}

	got := prepareAITurnMessages(history, 16, 1900)
	if len(got) != 6 {
		t.Fatalf("expected 6 alternating messages, got %d: %#v", len(got), got)
	}
	expectedRoles := []string{"assistant", "user", "assistant", "user", "assistant", "user"}
	for i, role := range expectedRoles {
		if got[i]["role"] != role {
			t.Fatalf("message %d role = %q, want %q", i, got[i]["role"], role)
		}
	}
	if !strings.Contains(got[4]["content"], "Okay, I’m starting") || !strings.Contains(got[4]["content"], "Built and staged image frontend successfully.") {
		t.Fatalf("expected merged assistant build messages, got %q", got[4]["content"])
	}
	if strings.Contains(got[5]["content"], "temporary error") {
		t.Fatalf("localOnly message leaked into payload: %#v", got)
	}
	if !strings.Contains(got[5]["content"], "i want you to run an image") || !strings.Contains(got[5]["content"], "just run the image bro") {
		t.Fatalf("expected merged user messages after skipped localOnly, got %q", got[5]["content"])
	}
}

func TestPrepareAITurnMessagesTruncatesRunes(t *testing.T) {
	long := strings.Repeat("a", 2500)
	got := prepareAITurnMessages([]chatMessage{{role: "user", content: long}}, 16, 1900)
	if len(got) != 1 {
		t.Fatalf("expected 1 message, got %d", len(got))
	}
	if len([]rune(got[0]["content"])) != 1900 {
		t.Fatalf("expected 1900 runes, got %d", len([]rune(got[0]["content"])))
	}
}

func TestDirectRunRequestAndResolveRunImage(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		{"i want you to run an image", true},
		{"just run the image bro", true},
		{"run it", true},
		{"please start frontend", true},
		{"how do i run an image", false},
		{"what ?", false},
	}
	for _, tc := range cases {
		if got := isDirectRunRequest(tc.msg); got != tc.want {
			t.Errorf("isDirectRunRequest(%q) = %v, want %v", tc.msg, got, tc.want)
		}
	}

	single := appModel{images: []string{"frontend"}}
	if got := single.resolveRunImage("i want you to run an image"); got != "frontend" {
		t.Fatalf("single image generic run resolved to %q, want %q", got, "frontend")
	}
	if got := single.resolveRunImage("just run the image bro"); got != "frontend" {
		t.Fatalf("single image 'just run the image bro' resolved to %q, want %q", got, "frontend")
	}
	if got := single.resolveRunImage("run nginx"); got != "" {
		t.Fatalf("explicit unknown image 'run nginx' resolved to %q, want empty", got)
	}

	multi := appModel{images: []string{"backend", "frontend"}, lastBuiltImage: "frontend"}
	if got := multi.resolveRunImage("i want you to run an image"); got != "" {
		t.Fatalf("ambiguous multi-image generic run resolved to %q, want empty", got)
	}
	if got := multi.resolveRunImage("run this image"); got != "frontend" {
		t.Fatalf("multi-image 'run this image' with lastBuiltImage resolved to %q, want %q", got, "frontend")
	}
	if got := multi.resolveRunImage("run backnd"); got != "backend" {
		t.Fatalf("multi-image typo match resolved to %q, want %q", got, "backend")
	}
}

func TestAITurnErrorMarksLocalOnlyAndIncludesReason(t *testing.T) {
	m := appModel{
		screen: screenAIBuild,
		aiMessages: []chatMessage{
			{role: "assistant", content: "Hi"},
			{role: "user", content: "run it"},
		},
		aiPending:        true,
		busy:             true,
		pendingRunIntent: true,
	}
	nextModel, _ := m.Update(aiTurnMsg{err: errors.New("network timeout")})
	updated := nextModel.(appModel)
	if updated.aiPending || updated.busy || updated.pendingRunIntent {
		t.Fatalf("expected pending/busy flags cleared on error")
	}
	last := updated.aiMessages[len(updated.aiMessages)-1]
	if !last.localOnly {
		t.Fatalf("expected error fallback message to be marked localOnly")
	}
	if !strings.Contains(last.content, "network timeout") {
		t.Fatalf("expected error reason inside chat message, got %q", last.content)
	}
}

func TestRenderHomeViewWideAndNarrow(t *testing.T) {
	port := 8080
	pub := 49152
	m := appModel{
		screen: screenHome,
		width:  100,
		height: 30,
		images: []string{"frontend", "backend"},
		containers: []containerView{
			{ID: "abc123456789", Image: "frontend", Status: "RUNNING", ContainerPort: &port, PublishedPort: &pub, PortReady: true},
		},
	}
	wide := m.View()
	for _, want := range []string{"IMAGES", "RUNNING", "CONTAINERS", "ACTIONS", "LIVE WORKSPACE", "http://127.0.0.1:49152", "Work With Docker AI"} {
		if !strings.Contains(wide, want) {
			t.Fatalf("wide home view missing %q:\n%s", want, wide)
		}
	}

	m.width = 45
	narrow := m.View()
	for _, want := range []string{"IMAGES", "ACTIONS", "LIVE WORKSPACE", "Work With Docker AI"} {
		if !strings.Contains(narrow, want) {
			t.Fatalf("narrow home view missing %q:\n%s", want, narrow)
		}
	}

	if got, want := homeCardStyle(24).GetBorderTopForeground(), homeCardBorderColor(); got != want {
		t.Fatalf("home card border foreground = %#v, want %#v", got, want)
	}
}

