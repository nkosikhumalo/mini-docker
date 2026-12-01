package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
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

func TestRenderAIChatViewWideAndNarrow(t *testing.T) {
	port := 8080
	pub := 49152
	m := appModel{
		screen:  screenAIBuild,
		width:   100,
		height:  30,
		online:  true,
		aiFocus: 1,
		images:  []string{"frontend", "backend"},
		containers: []containerView{
			{ID: "abc123456789", Image: "frontend", Status: "RUNNING", ContainerPort: &port, PublishedPort: &pub, PortReady: true},
		},
		aiMessages: []chatMessage{
			{role: "user", content: "build and run frontend"},
			{role: "assistant", content: "I built the image.\n- Vite static bundle\n- Open http://127.0.0.1:49152."},
		},
	}

	wide := m.View()
	for _, want := range []string{"MINIDOCK  DOCKER AI", "Project folder:", "build and run frontend", "MiniDock AI", "• Vite static bundle", "http://127.0.0.1:49152", "Ask Docker AI"} {
		if !strings.Contains(wide, want) {
			t.Fatalf("wide AI chat view missing %q:\n%s", want, wide)
		}
	}
	if gotLines := strings.Count(wide, "\n") + 1; gotLines > m.height {
		t.Fatalf("wide AI chat view exceeded terminal height %d: got %d lines", m.height, gotLines)
	}

	m.width = 44
	m.height = 24
	narrow := m.View()
	for _, want := range []string{"MINIDOCK  DOCKER AI", "Project folder:", "MiniDock AI", "build and run frontend"} {
		if !strings.Contains(narrow, want) {
			t.Fatalf("narrow AI chat view missing %q:\n%s", want, narrow)
		}
	}
	if gotLines := strings.Count(narrow, "\n") + 1; gotLines > m.height {
		t.Fatalf("narrow AI chat view exceeded terminal height %d: got %d lines", m.height, gotLines)
	}

	t.Setenv("NO_COLOR", "1")
	noColor := m.View()
	if !strings.Contains(noColor, "MiniDock AI") {
		t.Fatalf("NO_COLOR AI chat view missing expected text")
	}
}

func TestRenderAIChatViewThinkingAndHints(t *testing.T) {
	m := appModel{
		screen:          screenAIBuild,
		width:           96,
		height:          28,
		online:          true,
		aiFocus:         1,
		aiPending:       true,
		aiThinkingFrame: 2,
		aiMessages: []chatMessage{
			{role: "user", content: "build backend"},
		},
	}
	thinkingView := m.View()
	if !strings.Contains(thinkingView, "Thinking through your request") {
		t.Fatalf("expected thinking indicator in chat transcript:\n%s", thinkingView)
	}
	if !strings.Contains(thinkingView, "Waiting for Docker AI response") {
		t.Fatalf("expected waiting placeholder in composer:\n%s", thinkingView)
	}

	m.aiPending = false
	m.aiImageName = "backend"
	m.aiPlan = &buildPlan{Summary: "Go backend", Options: []buildOption{{ID: "build", Title: "Go static binary"}}}
	planView := m.View()
	if !strings.Contains(planView, "Plan ready") || !strings.Contains(planView, "backend") {
		t.Fatalf("expected build plan hint in chat view:\n%s", planView)
	}

	m.aiPlan = nil
	m.aiRunPlan = &aiRunPlan{Image: "frontend"}
	runView := m.View()
	if !strings.Contains(runView, "Launch ready") || !strings.Contains(runView, "frontend") {
		t.Fatalf("expected launch ready hint in chat view:\n%s", runView)
	}
}

func TestAIChatScrollAndHeightClamp(t *testing.T) {
	msgs := make([]chatMessage, 0, 16)
	for i := 1; i <= 8; i++ {
		msgs = append(msgs,
			chatMessage{role: "user", content: fmt.Sprintf("request number %d", i)},
			chatMessage{role: "assistant", content: fmt.Sprintf("response line for turn %d", i)},
		)
	}
	m := appModel{
		screen:     screenAIBuild,
		width:      90,
		height:     24,
		online:     true,
		aiFocus:    1,
		aiMessages: msgs,
	}

	bottom := m.View()
	if gotLines := strings.Count(bottom, "\n") + 1; gotLines > m.height {
		t.Fatalf("chat view exceeded height %d: got %d", m.height, gotLines)
	}
	if !strings.Contains(bottom, "response line for turn 8") {
		t.Fatalf("expected latest message at bottom:\n%s", bottom)
	}
	if strings.Contains(bottom, "request number 1") {
		t.Fatalf("did not expect oldest message when scrolled to bottom:\n%s", bottom)
	}

	for i := 0; i < 10; i++ {
		next, _ := m.handleAIBuildKey(tea.KeyMsg{Type: tea.KeyPgUp})
		m = next.(appModel)
	}
	if m.aiScroll <= 0 {
		t.Fatalf("expected positive aiScroll after PgUp, got %d", m.aiScroll)
	}
	if maxScroll := m.aiChatMaxScroll(); m.aiScroll > maxScroll {
		t.Fatalf("expected aiScroll <= maxScroll (%d), got %d", maxScroll, m.aiScroll)
	}
	scrolledUp := m.View()
	if !strings.Contains(scrolledUp, "request number 1") {
		t.Fatalf("expected earliest message after scrolling up:\n%s", scrolledUp)
	}

	m.appendAIMessage(chatMessage{role: "user", content: "new message"})
	if m.aiScroll != 0 {
		t.Fatalf("expected appendAIMessage to reset aiScroll to 0, got %d", m.aiScroll)
	}
}

func TestAIChatArrowAndMouseScrolling(t *testing.T) {
	msgs := make([]chatMessage, 0, 16)
	for i := 1; i <= 8; i++ {
		msgs = append(msgs,
			chatMessage{role: "user", content: fmt.Sprintf("user prompt %d", i)},
			chatMessage{role: "assistant", content: fmt.Sprintf("assistant reply %d", i)},
		)
	}
	m := appModel{
		screen:     screenAIBuild,
		width:      90,
		height:     24,
		online:     true,
		aiFocus:    aiFocusComposer,
		aiMessages: msgs,
	}

	// Up from composer enters chat scroll mode and scrolls up 1 line.
	next, _ := m.handleAIBuildKey(tea.KeyMsg{Type: tea.KeyUp})
	m = next.(appModel)
	if m.aiFocus != aiFocusChat {
		t.Fatalf("expected Up from composer to enter aiFocusChat, got %d", m.aiFocus)
	}
	if m.aiScroll != 1 {
		t.Fatalf("expected Up from composer to scroll 1 line, got %d", m.aiScroll)
	}
	if view := m.View(); !strings.Contains(view, "CHAT SCROLL") {
		t.Fatalf("expected CHAT SCROLL badge when chat is focused:\n%s", view)
	}

	// Typing letters in chat scroll mode (other than scroll shortcuts) must not panic or modify fields.
	next, _ = m.handleAIBuildKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	m = next.(appModel)

	// Home jumps to top; Down at bottom returns to composer.
	next, _ = m.handleAIBuildKey(tea.KeyMsg{Type: tea.KeyHome})
	m = next.(appModel)
	if m.aiScroll != m.aiChatMaxScroll() || m.aiScroll == 0 {
		t.Fatalf("expected Home to scroll to max (%d), got %d", m.aiChatMaxScroll(), m.aiScroll)
	}
	if view := m.View(); !strings.Contains(view, "user prompt 1") {
		t.Fatalf("expected earliest message visible at top:\n%s", view)
	}

	next, _ = m.handleAIBuildKey(tea.KeyMsg{Type: tea.KeyEnd})
	m = next.(appModel)
	if m.aiScroll != 0 {
		t.Fatalf("expected End to jump to bottom (0), got %d", m.aiScroll)
	}

	next, _ = m.handleAIBuildKey(tea.KeyMsg{Type: tea.KeyDown})
	m = next.(appModel)
	if m.aiFocus != aiFocusComposer {
		t.Fatalf("expected Down at bottom of chat to return to aiFocusComposer, got %d", m.aiFocus)
	}

	// Mouse wheel up/down scrolls directly from any focus.
	next, _ = m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp, Action: tea.MouseActionPress})
	m = next.(appModel)
	if m.aiScroll != 3 {
		t.Fatalf("expected wheel up to scroll 3 lines, got %d", m.aiScroll)
	}
	next, _ = m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelDown, Action: tea.MouseActionPress})
	m = next.(appModel)
	if m.aiScroll != 0 {
		t.Fatalf("expected wheel down to return to 0, got %d", m.aiScroll)
	}
}

func TestAIBuildKeyEditing(t *testing.T) {
	m := appModel{
		screen:   screenAIBuild,
		aiFocus:  1,
		aiFields: [2]string{"", "build frontend app"},
	}

	next, _ := m.handleAIBuildKey(tea.KeyMsg{Type: tea.KeyCtrlW})
	m = next.(appModel)
	if m.aiFields[1] != "build frontend " {
		t.Fatalf("after Ctrl+W got %q, want %q", m.aiFields[1], "build frontend ")
	}

	next, _ = m.handleAIBuildKey(tea.KeyMsg{Type: tea.KeyCtrlU})
	m = next.(appModel)
	if m.aiFields[1] != "" {
		t.Fatalf("after Ctrl+U got %q, want empty", m.aiFields[1])
	}

	next, _ = m.handleAIBuildKey(tea.KeyMsg{Type: tea.KeyTab})
	m = next.(appModel)
	if m.aiFocus != 0 {
		t.Fatalf("after Tab got aiFocus=%d, want 0", m.aiFocus)
	}

	next, _ = m.handleAIBuildKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("companion\nfrontend")})
	m = next.(appModel)
	if m.aiFields[0] != "companion frontend" {
		t.Fatalf("after sanitized paste got %q, want %q", m.aiFields[0], "companion frontend")
	}
}

