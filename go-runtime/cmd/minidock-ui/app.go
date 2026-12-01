package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type appScreen int

const (
	screenHome appScreen = iota
	screenImages
	screenContainers
	screenAIBuild
	screenBuildProgress
	screenDetails
	screenLogs
)

type containerView struct {
	ID            string   `json:"id"`
	Image         string   `json:"image"`
	Command       []string `json:"command"`
	NetworkIP     string   `json:"networkIp"`
	ContainerPort *int     `json:"containerPort"`
	PublishedPort *int     `json:"publishedPort"`
	PortReady     bool     `json:"portReady"`
	PID           *int     `json:"pid"`
	Status        string   `json:"status"`
	ExitCode      *int     `json:"exitCode"`
	Error         string   `json:"error"`
}

type overviewMsg struct {
	images     []string
	containers []containerView
	err        error
	manual     bool
}

type appResultMsg struct {
	action    string
	id        string
	container *containerView
	logs      string
	err       error
}

type appBatchCreatedMsg struct {
	created []*containerView
	errs    []error
}

type aiBuildReply struct {
	Kind          string        `json:"kind"`
	Question      string        `json:"question"`
	Message       string        `json:"message"`
	Summary       string        `json:"summary"`
	ImageName     string        `json:"image_name"`
	ProjectDir    string        `json:"project_dir"`
	Options       []buildOption `json:"options"`
	Image         string        `json:"image"`
	Images        []string      `json:"images"`
	Command       []string      `json:"command"`
	ContainerPort *int          `json:"container_port"`
}

type aiRunPlan struct {
	Image         string
	Command       []string
	ContainerPort *int
}

var aiRunURLPattern = regexp.MustCompile(`https?://[^\s]+`)
var directRunRequestPattern = regexp.MustCompile(`\b(?:can|could|would|will)\s+(?:you|we)\s+(?:please\s+|just\s+)?(?:run|start|launch)\b|\bplease\s+(?:just\s+)?(?:run|start|launch)\b|\b(?:i\s+want(?:\s+you)?\s+to|i'd\s+like(?:\s+you)?\s+to|id\s+like(?:\s+you)?\s+to|i\s+wanna|let's|lets)\s+(?:run|start|launch)\b|^(?:(?:hi|hii|hello|hey|ok|okay|bro|just|now|please|go\s+ahead(?:\s+and)?)[,!.:\s]+)*(?:run|start|launch)\s+(?:an?|the|this|that|my|it|image|container|[a-z0-9][a-z0-9._-]*)\b`)
var genericRunReferencePattern = regexp.MustCompile(`\b(?:run|start|launch)\s+(?:an?|the|this|that|my)\s+(?:(?:staged|built|new|local)\s+)*(?:image|container|app)\b|\b(?:run|start|launch)\s+it\b`)
var specificBuiltReferencePattern = regexp.MustCompile(`\b(?:this|that|the)\s+(?:(?:staged|built|new|local)\s+)*(?:image|container|app)\b|\bit\b`)
var wantsRunOrLinkPattern = regexp.MustCompile(`\b(?:give\s+(?:me\s+)?(?:the\s+)?(?:link|url)|get\s+(?:the\s+)?(?:link|url)|show\s+(?:me\s+)?(?:the\s+)?(?:link|url)|with\s+(?:the\s+)?(?:link|url)|and\s+(?:run|start|launch)\b|where\s+is\s+(?:the\s+)?(?:link|url))\b`)
var imageMentionTokenPattern = regexp.MustCompile(`[a-z0-9][a-z0-9._-]*`)

type aiTurnMsg struct {
	reply aiBuildReply
	err   error
}

type aiThinkingTickMsg struct{}

type aiBuildMsg struct {
	path string
	err  error
}

type buildEvent struct {
	line string
	path string
	err  error
	done bool
}

type buildSession struct {
	events chan buildEvent
	cancel context.CancelFunc
	ctx    context.Context
}

type aiBuildStartedMsg struct{ session *buildSession }

type aiBuildPollMsg struct{ session *buildSession }

type chatMessage struct {
	role      string
	content   string
	localOnly bool
}

type refreshTick time.Time

type startupPollTickMsg struct{}

type appModel struct {
	apiURL             string
	screen             appScreen
	images             []string
	containers         []containerView
	selected           int
	pendingStartIDs    map[string]bool
	width              int
	height             int
	online             bool
	loading            bool
	busy               bool
	confirmStop        bool
	confirmDelete      bool
	deleteID           string
	imageDeleteConfirm string
	notice             string
	errText            string
	aiFields           [2]string
	aiFocus            int
	aiMessages         []chatMessage
	aiPlan             *buildPlan
	aiRunPlan          *aiRunPlan
	pendingRunIntent   bool
	runAfterBuild      bool
	matchedRunImage    string
	lastBuiltImage     string
	aiImageName        string
	aiSelected         int
	aiPending          bool
	aiThinkingFrame    int
	aiScroll           int
	buildSession       *buildSession
	buildLogs          []string
	buildDone          bool
	buildErr           string
	buildPath          string
	nextSelected       int
	detail             *containerView
	logs               string
	logOffset          int
}

const (
	aiFocusFolder   = 0
	aiFocusComposer = 1
	aiFocusChat     = 2
)

func runApp(apiURL string) error {
	if apiURL == "" {
		apiURL = os.Getenv("MINIDOCK_API_URL")
	}
	if apiURL == "" {
		apiURL = "http://127.0.0.1:8080"
	}
	model := appModel{
		apiURL:          strings.TrimRight(apiURL, "/"),
		screen:          screenHome,
		loading:         true,
		pendingStartIDs: make(map[string]bool),
	}
	final, err := tea.NewProgram(model, tea.WithMouseCellMotion()).Run()
	if finished, ok := final.(appModel); ok && finished.buildSession != nil && !finished.buildDone {
		finished.buildSession.cancel()
	}
	if errors.Is(err, tea.ErrInterrupted) {
		return nil
	}
	return err
}

func (m appModel) Init() tea.Cmd {
	return tea.Batch(m.fetchOverview(), tickRefresh())
}

func (m appModel) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	switch message := message.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = message.Width, message.Height
	case overviewMsg:
		m.loading = false
		m.online = message.err == nil
		if message.err != nil {
			m.errText = message.err.Error()
		} else {
			m.images, m.containers = message.images, message.containers
			m.errText = ""
			if message.manual {
				m.notice = fmt.Sprintf("Refreshed: %d images and %d container records.", len(m.images), len(m.containers))
			}
			if len(m.pendingStartIDs) > 0 {
				for _, container := range m.containers {
					if !m.pendingStartIDs[container.ID] {
						continue
					}
					if strings.EqualFold(container.Status, "RUNNING") {
						if container.ContainerPort != nil && container.PublishedPort != nil {
							if container.PortReady {
								m.notice = fmt.Sprintf("Container %s (%s) is RUNNING · App port %d → localhost:%d · Open http://127.0.0.1:%d",
									container.ID, container.Image, *container.ContainerPort, *container.PublishedPort, *container.PublishedPort)
								if m.screen == screenAIBuild {
									m.appendAIMessage(chatMessage{
										role:    "assistant",
										content: fmt.Sprintf("It’s running. %s (%s) app port %d is available at http://127.0.0.1:%d.", container.Image, container.ID, *container.ContainerPort, *container.PublishedPort),
									})
								}
								delete(m.pendingStartIDs, container.ID)
							} else {
								m.notice = fmt.Sprintf("Container %s (%s) is RUNNING · App port %d → localhost:%d (waiting for HTTP response)",
									container.ID, container.Image, *container.ContainerPort, *container.PublishedPort)
							}
						} else {
							m.notice = "Container " + container.ID + " (" + container.Image + ") is RUNNING · no app port is configured in this image"
							if m.screen == screenAIBuild {
								m.appendAIMessage(chatMessage{role: "assistant", content: "It’s running, but this image doesn’t declare a web port. You can still interact with it as a container; tell me if you want to expose a port."})
							}
							delete(m.pendingStartIDs, container.ID)
						}
					} else if isActiveStatus(container.Status) {
						m.notice = "Container " + container.ID + " is " + strings.ToUpper(container.Status)
					} else {
						m.notice = "Container " + container.ID + " is no longer running (" + strings.ToUpper(container.Status)
						if container.ExitCode != nil {
							m.notice += fmt.Sprintf(", exit code %d", *container.ExitCode)
						}
						m.notice += "). Open Containers, select it, then press Enter for details or l for logs."
						if m.screen == screenAIBuild {
							m.appendAIMessage(chatMessage{role: "assistant", content: "The container stopped before becoming ready (" + strings.ToUpper(container.Status) + "). You can ask me to inspect its logs or adjust how it starts."})
						}
						delete(m.pendingStartIDs, container.ID)
					}
				}
			}
			m.clampSelection()
			if len(m.pendingStartIDs) > 0 || m.hasPendingPortReadiness() {
				return m, tickStartupPoll()
			}
		}
	case startupPollTickMsg:
		if len(m.pendingStartIDs) > 0 || m.hasPendingPortReadiness() {
			return m, m.fetchOverview()
		}
	case appBatchCreatedMsg:
		m.busy = false
		if m.pendingStartIDs == nil {
			m.pendingStartIDs = make(map[string]bool)
		}
		var createdLabels []string
		for _, created := range message.created {
			if created == nil {
				continue
			}
			m.pendingStartIDs[created.ID] = true
			if created.PublishedPort != nil {
				createdLabels = append(createdLabels, fmt.Sprintf("%s (%s → http://127.0.0.1:%d)", created.Image, created.ID, *created.PublishedPort))
			} else {
				createdLabels = append(createdLabels, fmt.Sprintf("%s (%s)", created.Image, created.ID))
			}
		}
		if len(createdLabels) > 0 {
			m.notice = "Started " + strings.Join(createdLabels, ", ") + " — checking port readiness…"
			if m.screen == screenAIBuild {
				m.appendAIMessage(chatMessage{
					role:    "assistant",
					content: "Started containers: " + strings.Join(createdLabels, ", ") + ". Checking that each app port responds.",
				})
			}
		}
		if len(message.errs) > 0 {
			parts := make([]string, 0, len(message.errs))
			for _, err := range message.errs {
				parts = append(parts, err.Error())
			}
			m.errText = strings.Join(parts, "; ")
			if m.screen == screenAIBuild {
				m.appendAIMessage(chatMessage{
					role:      "assistant",
					content:   "Some containers could not start: " + clean(m.errText),
					localOnly: true,
				})
			}
		} else {
			m.errText = ""
		}
		if len(message.created) > 0 {
			return m, tea.Batch(m.fetchOverview(), tickStartupPoll())
		}
		return m, nil
	case appResultMsg:
		m.busy, m.confirmStop, m.confirmDelete = false, false, false
		if message.err != nil {
			m.errText = message.err.Error()
			if m.screen == screenAIBuild && message.action == "created" {
				m.appendAIMessage(chatMessage{
					role:      "assistant",
					content:   "I couldn't start the container: " + clean(message.err.Error()),
					localOnly: true,
				})
				m.aiFocus = 1
			}
			return m, nil
		}
		m.errText = ""
		switch message.action {
		case "created":
			if m.pendingStartIDs == nil {
				m.pendingStartIDs = make(map[string]bool)
			}
			m.pendingStartIDs[message.container.ID] = true
			m.notice = "Checking container " + message.container.ID + " startup…"
			if m.screen == screenAIBuild {
				msg := "Container " + message.container.ID + " (" + message.container.Image + ") was created."
				if message.container.PublishedPort != nil {
					msg += fmt.Sprintf(" Assigned http://127.0.0.1:%d; checking that the app responds.", *message.container.PublishedPort)
				} else {
					msg += " Checking startup status."
				}
				m.appendAIMessage(chatMessage{role: "assistant", content: msg})
			} else {
				m.screen = screenHome
			}
			return m, tea.Batch(m.fetchOverview(), tickStartupPoll())
		case "stopped":
			m.notice = "Container stopped: " + message.container.ID
			if m.screen == screenDetails {
				m.detail = message.container
			}
			return m, m.fetchOverview()
		case "deleted":
			m.screen, m.detail = screenContainers, nil
			m.notice = "Container permanently deleted: " + message.id
			return m, m.fetchOverview()
		case "image-deleted":
			m.imageDeleteConfirm = ""
			m.notice = "Staged image deleted: " + message.id
			return m, m.fetchOverview()
		case "details":
			m.detail, m.screen = message.container, screenDetails
		case "logs":
			m.logs, m.logOffset, m.screen = message.logs, 0, screenLogs
		}
	case aiTurnMsg:
		m.aiPending, m.busy = false, false
		if message.err != nil {
			m.pendingRunIntent, m.matchedRunImage = false, ""
			m.errText = message.err.Error()
			if len(m.aiMessages) > 0 && m.aiMessages[len(m.aiMessages)-1].role == "user" {
				m.appendAIMessage(chatMessage{
					role:      "assistant",
					content:   "I couldn't complete that request: " + clean(message.err.Error()) + "\n\nYou can retry or rephrase your message.",
					localOnly: true,
				})
			}
			m.aiFocus = 1
			return m, nil
		}
		m.errText = ""
		if message.reply.ProjectDir != "" {
			m.aiFields[0] = message.reply.ProjectDir
		}
		if message.reply.Kind == "question" {
			m.appendAIMessage(chatMessage{role: "assistant", content: message.reply.Question})
			m.pendingRunIntent = m.pendingRunIntent && strings.Contains(strings.ToLower(message.reply.Question), "image")
			m.matchedRunImage = ""
			m.aiFocus = 1
		} else if message.reply.Kind == "message" {
			m.appendAIMessage(chatMessage{role: "assistant", content: message.reply.Message})
			m.pendingRunIntent, m.matchedRunImage = false, ""
			m.aiFocus = 1
		} else if message.reply.Kind == "plan" {
			recommendation := ""
			if len(message.reply.Options) > 0 {
				recommendation = "\n\nRecommended build: " + message.reply.Options[0].Title + ". Reply yes to build it"
				if m.runAfterBuild {
					recommendation += " (and I’ll start it and show the URL automatically)"
				}
				recommendation += ", or tell me what you want changed."
			}
			m.appendAIMessage(chatMessage{role: "assistant", content: message.reply.Summary + recommendation})
			m.aiPlan = &buildPlan{Summary: message.reply.Summary, Options: message.reply.Options}
			m.aiImageName = message.reply.ImageName
			m.aiSelected = 0
			m.pendingRunIntent, m.matchedRunImage = false, ""
			m.aiFocus = 1
		} else if message.reply.Kind == "runs" {
			content := strings.TrimSpace(aiRunURLPattern.ReplaceAllString(message.reply.Message,
				"the actual URLs MiniDock shows after startup"))
			if content == "" {
				content = "Starting containers for " + strings.Join(message.reply.Images, ", ") + ". Each gets its own localhost URL."
			}
			m.appendAIMessage(chatMessage{role: "assistant", content: content})
			m.aiFocus = 1
			m.notice = "Starting " + fmt.Sprint(len(message.reply.Images)) + " containers…"
			m.busy = true
			m.aiRunPlan, m.pendingRunIntent, m.matchedRunImage, m.runAfterBuild = nil, false, "", false
			return m, m.startImages(message.reply.Images)
		} else if message.reply.Kind == "run" {
			m.aiRunPlan = &aiRunPlan{Image: message.reply.Image, Command: message.reply.Command,
				ContainerPort: message.reply.ContainerPort}
			lastUser := lastUserChatMessage(m.aiMessages)
			willAutoStart := m.pendingRunIntent || isDirectRunRequest(lastUser) || wantsRunOrLink(lastUser)
			content := strings.TrimSpace(aiRunURLPattern.ReplaceAllString(message.reply.Message,
				"the actual URL MiniDock shows after startup"))
			if content == "" {
				if willAutoStart {
					content = "MiniDock is starting this staged image using its saved startup details."
				} else {
					content = "I found staged image " + message.reply.Image + ". Reply yes if you want me to start it."
				}
			}
			if willAutoStart {
				if message.reply.ContainerPort != nil {
					content += " MiniDock assigns the host port automatically and shows the actual URL after the app is ready."
				} else {
					content += " MiniDock will check the image's saved app-port details and show the actual URL if it exposes a web app."
				}
			}
			m.appendAIMessage(chatMessage{role: "assistant", content: content})
			m.aiFocus = 1
			if willAutoStart {
				m.notice = "Starting container from image " + message.reply.Image + "…"
				m.busy = true
				command := m.createAIPlannedContainer()
				m.aiRunPlan, m.pendingRunIntent, m.matchedRunImage = nil, false, ""
				return m, command
			}
		}
	case aiThinkingTickMsg:
		if m.aiPending {
			m.aiThinkingFrame++
			return m, tickAIThinking()
		}
	case aiBuildMsg:
		m.busy = false
		if message.err != nil {
			m.errText = "Image build failed: " + message.err.Error()
			return m, nil
		}
		m.screen = screenHome
		m.errText = ""
		m.notice = "Image built and staged as " + m.aiImageName
		if message.path != "" {
			m.notice += " at " + message.path
		}
		m.notice += ". Images refreshed."
		m.aiPlan = nil
		return m, m.fetchOverview()
	case aiBuildStartedMsg:
		m.buildSession = message.session
		m.buildLogs = nil
		m.buildDone, m.buildErr, m.buildPath = false, "", ""
		m.nextSelected, m.busy = 0, true
		m.screen = screenBuildProgress
		return m, pollBuild(message.session)
	case aiBuildPollMsg:
		if message.session != m.buildSession {
			return m, nil
		}
		for {
			select {
			case event, open := <-message.session.events:
				if !open {
					return m, nil
				}
				if event.line != "" && !isStagedImageJSON(event.line) {
					m.buildLogs = append(m.buildLogs, event.line)
					if len(m.buildLogs) > 300 {
						m.buildLogs = m.buildLogs[len(m.buildLogs)-300:]
					}
				}
				if event.done {
					message.session.cancel()
					m.buildDone, m.busy = true, false
					m.buildPath = event.path
					if event.err != nil {
						m.buildErr = event.err.Error()
						m.screen = screenAIBuild
						m.aiPlan = nil
						m.aiFocus = 1
						m.appendAIMessage(chatMessage{role: "assistant", content: "The image build failed: " + event.err.Error() + "\n\nTell me what you want to try next, or ask me to explain the error."})
					} else {
						m.screen = screenAIBuild
						m.aiPlan = nil
						m.aiFocus = 1
						m.lastBuiltImage = m.aiImageName
						if !containsImage(m.images, m.aiImageName) {
							m.images = append(m.images, m.aiImageName)
						}
						if m.runAfterBuild {
							m.runAfterBuild = false
							content := "Built and staged image " + m.aiImageName + " successfully."
							if event.path != "" {
								content += "\nSaved at: " + event.path
							}
							content += "\n\nStarting a container from " + m.aiImageName + " now and checking its app port for the URL…"
							m.appendAIMessage(chatMessage{role: "assistant", content: content})
							m.busy = true
							return m, tea.Batch(m.fetchOverview(), m.startImage(m.aiImageName))
						}
						content := "Built and staged image " + m.aiImageName + " successfully."
						if event.path != "" {
							content += "\nSaved at: " + event.path
						}
						content += "\n\nWhat would you like to do next? You can ask me to run this image or make another build."
						m.appendAIMessage(chatMessage{role: "assistant", content: content})
					}
					return m, m.fetchOverview()
				}
			default:
				return m, pollBuild(message.session)
			}
		}
	case refreshTick:
		return m, tea.Batch(m.fetchOverview(), tickRefresh())
	case tea.MouseMsg:
		switch m.screen {
		case screenAIBuild:
			return m.handleAIChatMouse(message)
		case screenLogs:
			lines := strings.Split(m.logs, "\n")
			switch message.Button {
			case tea.MouseButtonWheelUp:
				m.logOffset = max(0, m.logOffset-3)
			case tea.MouseButtonWheelDown:
				if len(lines) > 0 {
					m.logOffset = min(len(lines)-1, m.logOffset+3)
				}
			}
		}
	case tea.KeyMsg:
		return m.handleKey(message)
	}
	return m, nil
}

func (m appModel) handleKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	name := key.String()
	if m.confirmStop {
		switch name {
		case "y", "Y", "enter":
			if m.detail != nil {
				m.busy = true
				return m, m.stopContainer(m.detail.ID)
			}
			if len(m.containers) > 0 && m.selected < len(m.containers) {
				m.busy = true
				return m, m.stopContainer(m.containers[m.selected].ID)
			}
		case "n", "N", "esc", "q":
			m.confirmStop = false
		}
		return m, nil
	}
	if m.confirmDelete {
		switch name {
		case "y", "Y", "enter":
			m.busy = true
			return m, m.deleteContainer(m.deleteID)
		case "n", "N", "esc":
			m.confirmDelete = false
		}
		return m, nil
	}
	if m.imageDeleteConfirm != "" {
		switch name {
		case "y", "Y", "enter":
			image := m.imageDeleteConfirm
			m.busy = true
			return m, m.deleteImage(image)
		case "n", "N", "esc", "q":
			m.imageDeleteConfirm = ""
		}
		return m, nil
	}
	if m.screen == screenAIBuild {
		return m.handleAIBuildKey(key)
	}
	if m.screen == screenBuildProgress {
		return m.handleBuildProgressKey(key)
	}
	if m.screen == screenLogs {
		lines := strings.Split(m.logs, "\n")
		switch name {
		case "esc", "backspace", "q":
			m.screen = screenDetails
		case "up", "k":
			if m.logOffset > 0 {
				m.logOffset--
			}
		case "down", "j":
			if m.logOffset+1 < len(lines) {
				m.logOffset++
			}
		}
		return m, nil
	}

	switch m.screen {
	case screenHome:
		switch name {
		case "up", "k":
			m.selected = (m.selected - 1 + 6) % 6
		case "down", "j":
			m.selected = (m.selected + 1) % 6
		case "i":
			m.screen, m.selected = screenImages, 0
		case "c":
			m.screen, m.selected = screenContainers, 0
		case "n":
			m.screen, m.selected = screenImages, 0
		case "b":
			m.openAIBuildForm()
		case "r":
			m.loading = true
			m.errText, m.notice = "", ""
			return m, m.fetchOverview(true)
		case "q", "ctrl+c":
			return m, tea.Quit
		case "enter":
			switch m.selected {
			case 0:
				m.screen, m.selected = screenContainers, 0
			case 1:
				m.screen, m.selected = screenImages, 0
			case 2:
				m.screen, m.selected = screenImages, 0
			case 3:
				m.openAIBuildForm()
			case 4:
				m.loading = true
				m.errText, m.notice = "", ""
				return m, m.fetchOverview(true)
			case 5:
				return m, tea.Quit
			}
		}
	case screenImages:
		switch name {
		case "esc", "q":
			m.screen, m.selected = screenHome, 0
		case "up", "k":
			if len(m.images) > 0 {
				m.selected = (m.selected - 1 + len(m.images)) % len(m.images)
			}
		case "down", "j":
			if len(m.images) > 0 {
				m.selected = (m.selected + 1) % len(m.images)
			}
		case "enter":
			if len(m.images) > 0 {
				m.busy = true
				m.errText = ""
				return m, m.startImage(m.images[m.selected])
			}
		case "n":
			if len(m.images) > 0 {
				m.busy = true
				m.errText = ""
				return m, m.startImage(m.images[m.selected])
			}
		case "d":
			if len(m.images) > 0 && m.selected < len(m.images) {
				m.imageDeleteConfirm = m.images[m.selected]
			}
		case "r":
			m.loading = true
			m.errText, m.notice = "", ""
			return m, m.fetchOverview(true)
		}
	case screenContainers:
		switch name {
		case "esc", "q":
			m.screen, m.selected = screenHome, 0
		case "up", "k":
			if len(m.containers) > 0 {
				m.selected = (m.selected - 1 + len(m.containers)) % len(m.containers)
			}
		case "down", "j":
			if len(m.containers) > 0 {
				m.selected = (m.selected + 1) % len(m.containers)
			}
		case "enter":
			if len(m.containers) > 0 {
				m.busy = true
				return m, m.fetchDetails(m.containers[m.selected].ID)
			}
		case "s":
			if len(m.containers) > 0 {
				if isActiveStatus(m.containers[m.selected].Status) {
					m.confirmStop = true
				} else {
					m.errText = "This container has already stopped. Use d to delete it permanently."
				}
			}
		case "d":
			if len(m.containers) > 0 {
				m.prepareDelete(m.containers[m.selected])
			}
		case "r":
			m.loading = true
			m.errText, m.notice = "", ""
			return m, m.fetchOverview(true)
		case "n":
			m.screen, m.selected = screenImages, 0
		}
	case screenDetails:
		switch name {
		case "esc", "q":
			m.screen, m.detail = screenContainers, nil
		case "s":
			if m.detail != nil && isActiveStatus(m.detail.Status) {
				m.confirmStop = true
			} else {
				m.errText = "This container has already stopped. Use d to delete it permanently."
			}
		case "d":
			if m.detail != nil {
				m.prepareDelete(*m.detail)
			}
		case "l":
			if m.detail != nil {
				m.busy = true
				return m, m.fetchLogs(m.detail.ID)
			}
		case "r":
			if m.detail != nil {
				m.busy = true
				return m, m.fetchDetails(m.detail.ID)
			}
		}
	}
	return m, nil
}

func isActiveStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "PREPARING", "RUNNING", "STOPPING":
		return true
	default:
		return false
	}
}

func (m appModel) runningContainerCount() int {
	count := 0
	for _, container := range m.containers {
		if strings.EqualFold(container.Status, "RUNNING") {
			count++
		}
	}
	return count
}

func (m appModel) hasPendingPortReadiness() bool {
	for _, container := range m.containers {
		if isActiveStatus(container.Status) && container.ContainerPort != nil && container.PublishedPort != nil && !container.PortReady {
			return true
		}
	}
	return false
}

func isDeletableStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "EXITED", "STOPPED", "FAILED":
		return true
	default:
		return false
	}
}

func (m *appModel) prepareDelete(container containerView) {
	if !isDeletableStatus(container.Status) {
		m.errText = "Stop the container and wait for it to finish before deleting it permanently."
		return
	}
	m.errText = ""
	m.deleteID = container.ID
	m.confirmDelete = true
}

func (m appModel) handleBuildProgressKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	if !m.buildDone {
		return m, nil
	}
	options := m.nextBuildOptions()
	switch key.String() {
	case "up", "k":
		m.nextSelected = (m.nextSelected - 1 + len(options)) % len(options)
	case "down", "j":
		m.nextSelected = (m.nextSelected + 1) % len(options)
	case "q", "ctrl+c":
		return m, tea.Quit
	case "esc":
		m.screen = screenHome
	case "enter":
		switch options[m.nextSelected] {
		case "Run this image":
			m.busy = true
			m.notice = "Starting image " + m.aiImageName + "…"
			return m, m.startImage(m.aiImageName)
		case "Build another image":
			m.openAIBuildForm()
		case "View images":
			m.screen, m.selected = screenImages, 0
			m.loading = true
			return m, m.fetchOverview()
		case "Back to dashboard":
			m.screen = screenHome
		case "Exit MiniDock":
			return m, tea.Quit
		case "Return to AI chat":
			m.openAIBuildForm()
		}
	}
	return m, nil
}

func (m appModel) nextBuildOptions() []string {
	if m.buildErr != "" {
		return []string{"Return to AI chat", "Back to dashboard", "Exit MiniDock"}
	}
	return []string{"Run this image", "Build another image", "View images", "Back to dashboard", "Exit MiniDock"}
}

func isStagedImageJSON(line string) bool {
	if !json.Valid([]byte(line)) {
		return false
	}
	var result map[string]any
	return json.Unmarshal([]byte(line), &result) == nil && result["path"] != nil
}

func buildProgressPhase(logs []string) string {
	output := strings.ToLower(strings.Join(logs, "\n"))
	switch {
	case strings.Contains(output, "image archive created"):
		return "Staging the built image in MiniDock"
	case strings.Contains(output, "npm run build") || strings.Contains(output, "vite build"):
		return "Building frontend assets"
	case strings.Contains(output, "downloading a verified runtime") || strings.Contains(output, "selected node.js"):
		return "Preparing a compatible Node.js runtime"
	case strings.Contains(output, "jlink"):
		return "Preparing the bundled Java runtime"
	case strings.Contains(output, "mvnw") || strings.Contains(output, "maven"):
		return "Building the Java application"
	case strings.Contains(output, "go build"):
		return "Compiling the Go application"
	case len(logs) == 0:
		return "Preparing project and build tools"
	default:
		return "Running the selected project build"
	}
}

func (m *appModel) appendAIMessage(msg chatMessage) {
	m.aiMessages = append(m.aiMessages, msg)
	m.aiScroll = 0
}

func deleteTrailingWord(value string) string {
	runes := []rune(value)
	end := len(runes)
	for end > 0 && unicode.IsSpace(runes[end-1]) {
		end--
	}
	for end > 0 && !unicode.IsSpace(runes[end-1]) {
		end--
	}
	return string(runes[:end])
}

func sanitizeSingleLineRunes(runes []rune) string {
	var out strings.Builder
	for _, r := range runes {
		if r == '\r' || r == '\n' || r == '\t' {
			out.WriteRune(' ')
			continue
		}
		if r < 32 || (r >= 0x7f && r <= 0x9f) {
			continue
		}
		out.WriteRune(r)
	}
	return out.String()
}

func (m *appModel) scrollAIChatBy(delta int) {
	if delta > 0 {
		m.aiScroll = min(m.aiScroll+delta, m.aiChatMaxScroll())
	} else if delta < 0 {
		m.aiScroll = max(0, m.aiScroll+delta)
	}
}

func (m appModel) handleAIChatMouse(mouse tea.MouseMsg) (tea.Model, tea.Cmd) {
	switch mouse.Button {
	case tea.MouseButtonWheelUp:
		m.scrollAIChatBy(3)
	case tea.MouseButtonWheelDown:
		m.scrollAIChatBy(-3)
	}
	return m, nil
}

func (m appModel) handleAIBuildKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
	case "pgup":
		m.scrollAIChatBy(m.aiChatPageStep())
		return m, nil
	case "pgdown":
		m.scrollAIChatBy(-m.aiChatPageStep())
		return m, nil
	case "ctrl+up":
		m.scrollAIChatBy(2)
		return m, nil
	case "ctrl+down":
		m.scrollAIChatBy(-2)
		return m, nil
	}
	if m.busy && !m.aiPending {
		return m, nil
	}
	switch key.String() {
	case "esc":
		m.screen, m.errText = screenHome, ""
		return m, nil
	case "tab":
		switch m.aiFocus {
		case aiFocusComposer:
			m.aiFocus = aiFocusFolder
		case aiFocusFolder:
			m.aiFocus = aiFocusChat
		default:
			m.aiFocus = aiFocusComposer
		}
		return m, nil
	case "shift+tab":
		switch m.aiFocus {
		case aiFocusComposer:
			m.aiFocus = aiFocusChat
		case aiFocusChat:
			m.aiFocus = aiFocusFolder
		default:
			m.aiFocus = aiFocusComposer
		}
		return m, nil
	}

	if m.aiFocus == aiFocusChat {
		switch key.String() {
		case "up", "k":
			m.scrollAIChatBy(1)
		case "down", "j":
			if m.aiScroll > 0 {
				m.scrollAIChatBy(-1)
			} else {
				m.aiFocus = aiFocusComposer
			}
		case "home", "g":
			m.aiScroll = m.aiChatMaxScroll()
		case "end", "G":
			m.aiScroll = 0
		case "b":
			m.scrollAIChatBy(m.aiChatPageStep())
		case "f", " ":
			m.scrollAIChatBy(-m.aiChatPageStep())
		case "enter", "i":
			m.aiFocus = aiFocusComposer
		}
		return m, nil
	}

	switch key.String() {
	case "up":
		if m.aiFocus == aiFocusComposer {
			m.aiFocus = aiFocusChat
			if m.aiChatMaxScroll() > 0 {
				m.scrollAIChatBy(1)
			}
		} else {
			m.aiFocus = aiFocusComposer
		}
	case "down":
		if m.aiFocus == aiFocusFolder {
			m.aiFocus = aiFocusChat
		} else {
			m.aiFocus = aiFocusFolder
		}
	case "ctrl+s":
		return m.submitAIChat()
	case "enter":
		if m.aiFocus == aiFocusFolder {
			m.aiFocus = aiFocusComposer
			return m, nil
		}
		return m.submitAIChat()
	case "ctrl+u":
		if !m.aiPending {
			m.aiFields[m.aiFocus] = ""
		}
	case "ctrl+w":
		if !m.aiPending {
			m.aiFields[m.aiFocus] = deleteTrailingWord(m.aiFields[m.aiFocus])
		}
	case "backspace", "delete":
		if !m.aiPending {
			value := []rune(m.aiFields[m.aiFocus])
			if len(value) > 0 {
				m.aiFields[m.aiFocus] = string(value[:len(value)-1])
			}
		}
	default:
		if key.Type == tea.KeyRunes && !m.aiPending {
			m.aiFields[m.aiFocus] += sanitizeSingleLineRunes(key.Runes)
		} else if key.Type == tea.KeySpace && !m.aiPending {
			m.aiFields[m.aiFocus] += " "
		}
	}
	return m, nil
}

func (m *appModel) openAIBuildForm() {
	m.screen, m.aiFields, m.aiFocus = screenAIBuild, [2]string{}, 1
	m.aiMessages, m.aiPlan, m.aiImageName = []chatMessage{{role: "assistant", content: "Hi, I’m Docker AI. Tell me what you want to do. I can build a MiniDock image from a supported frontend or backend project, create and run a container from a staged image, check its app port and give you the URL, or help explain a project or build error. I’ll ask for a project folder or other details when I need them."}}, nil, ""
	m.aiRunPlan, m.aiScroll = nil, 0
	m.pendingRunIntent, m.runAfterBuild, m.matchedRunImage, m.lastBuiltImage = false, false, "", ""
	m.aiSelected, m.aiPending = 0, false
	m.errText, m.notice = "", ""
}

func (m appModel) submitAIChat() (tea.Model, tea.Cmd) {
	if m.aiPending {
		return m, nil
	}
	if strings.TrimSpace(m.aiFields[1]) == "" {
		m.errText = "Type what you want help building in the chat box."
		return m, nil
	}
	message := strings.TrimSpace(m.aiFields[1])
	if len([]rune(message)) > 2000 {
		m.errText = "Keep each message to 2,000 characters or less."
		return m, nil
	}
	continueRun := m.pendingRunIntent
	directRun := isDirectRunRequest(message)
	m.appendAIMessage(chatMessage{role: "user", content: message})
	m.aiFields[1] = ""
	if m.aiPlan != nil && affirmativeReply(message, false) {
		m.appendAIMessage(chatMessage{role: "assistant", content: "Okay, I’m starting the recommended local build now."})
		m.aiPending, m.busy, m.aiFocus = false, true, 1
		return m, m.buildAIImage()
	}
	if m.aiRunPlan != nil && affirmativeReply(message, true) {
		m.appendAIMessage(chatMessage{role: "assistant", content: "Okay, I’m starting that container now."})
		m.aiPending, m.busy, m.aiFocus = false, true, 1
		command := m.createAIPlannedContainer()
		m.aiRunPlan = nil
		return m, command
	}
	m.runAfterBuild = wantsRunOrLink(message)
	if directRun || continueRun {
		m.pendingRunIntent = true
		m.matchedRunImage = m.resolveRunImage(message)
	} else {
		m.pendingRunIntent, m.matchedRunImage = false, ""
	}
	m.aiPlan, m.aiRunPlan, m.errText = nil, nil, ""
	m.aiPending, m.busy, m.aiThinkingFrame = true, true, 0
	return m, m.requestAITurn()
}

func affirmativeReply(message string, run bool) bool {
	value := strings.ToLower(strings.TrimSpace(message))
	value = strings.Join(strings.FieldsFunc(value, func(character rune) bool {
		return unicode.IsPunct(character) || unicode.IsSpace(character)
	}), " ")
	switch value {
	case "yes", "yeah", "yep", "sure", "okay", "ok", "go ahead", "do it", "please do":
		return true
	}
	if run {
		switch value {
		case "start it", "run it", "yes start it", "yes run it", "yes please start it", "yes please run it":
			return true
		}
	} else {
		switch value {
		case "build it", "yes build it", "yes please build it", "build the image", "yes build the image", "go build it":
			return true
		}
	}
	return false
}

func (m appModel) requestAITurn() tea.Cmd {
	repository := strings.TrimSpace(os.Getenv("MINIDOCK_REPO"))
	if repository == "" {
		if executable, err := os.Executable(); err == nil {
			repository = filepath.Dir(filepath.Dir(executable))
		}
	}
	messages := prepareAITurnMessages(m.aiMessages, 16, 1900)
	images := m.images
	if images == nil {
		images = []string{}
	}
	payloadData := map[string]any{"messages": messages, "images": images, "containers": m.aiContainerSummaries()}
	if m.matchedRunImage != "" {
		payloadData["matched_image"] = m.matchedRunImage
	}
	payload, _ := json.Marshal(payloadData)
	projectDir := strings.TrimSpace(m.aiFields[0])
	if projectDir == "" {
		projectDir = "."
	}
	command := exec.Command(filepath.Join(repository, "bin", "minidock"), "ask-build-turn",
		projectDir, "")
	command.Env = replaceEnv(os.Environ(), "MINIDOCK_API_URL", m.apiURL)
	command.Env = replaceEnv(command.Env, "MINIDOCK_REPO", repository)
	command.Stdin = bytes.NewReader(payload)
	request := func() tea.Msg {
		var stderr bytes.Buffer
		command.Stderr = &stderr
		output, err := command.Output()
		if err != nil {
			message := strings.TrimSpace(stderr.String())
			if message == "" {
				message = err.Error()
			}
			return aiTurnMsg{err: errors.New(message)}
		}
		var reply aiBuildReply
		if err := json.Unmarshal(output, &reply); err != nil {
			return aiTurnMsg{err: fmt.Errorf("invalid AI response: %w", err)}
		}
		if reply.Kind == "question" && strings.TrimSpace(reply.Question) != "" ||
			reply.Kind == "message" && strings.TrimSpace(reply.Message) != "" ||
			reply.Kind == "plan" && len(reply.Options) > 0 && reply.ImageName != "" && reply.ProjectDir != "" ||
			validAIRunsReply(reply, images) ||
			validAIRunReply(reply, images) {
			return aiTurnMsg{reply: reply}
		}
		if reply.Kind == "run" || reply.Kind == "runs" {
			return aiTurnMsg{err: errors.New("AI returned an invalid run proposal: the image must be staged and any supplied port must be valid")}
		}
		if reply.Kind != "question" && reply.Kind != "message" && reply.Kind != "plan" {
			return aiTurnMsg{err: errors.New("AI response was missing a question, message, build plan, or run proposal")}
		}
		return aiTurnMsg{err: errors.New("AI returned an empty response or unsupported build plan")}
	}
	return tea.Batch(request, tickAIThinking())
}

func (m appModel) aiContainerSummaries() []map[string]any {
	out := make([]map[string]any, 0, len(m.containers))
	for _, container := range m.containers {
		if !isActiveStatus(container.Status) {
			continue
		}
		entry := map[string]any{
			"id":         container.ID,
			"image":      container.Image,
			"status":     container.Status,
			"port_ready": container.PortReady,
		}
		if container.ContainerPort != nil {
			entry["container_port"] = *container.ContainerPort
		}
		if container.PublishedPort != nil {
			entry["published_port"] = *container.PublishedPort
		}
		out = append(out, entry)
	}
	return out
}

func validAIRunsReply(reply aiBuildReply, images []string) bool {
	if reply.Kind != "runs" || len(reply.Images) == 0 {
		return false
	}
	for _, target := range reply.Images {
		if strings.TrimSpace(target) == "" || !containsImage(images, target) {
			return false
		}
	}
	return true
}

func validAIRunReply(reply aiBuildReply, images []string) bool {
	if reply.Kind != "run" || strings.TrimSpace(reply.Image) == "" || len(reply.Command) > 32 {
		return false
	}
	staged := false
	for _, image := range images {
		if image == reply.Image {
			staged = true
			break
		}
	}
	if !staged {
		return false
	}
	for _, argument := range reply.Command {
		if argument == "" || len(argument) > 4096 || strings.IndexByte(argument, 0) >= 0 {
			return false
		}
	}
	return reply.ContainerPort == nil || (*reply.ContainerPort >= 1 && *reply.ContainerPort <= 65535)
}

func lastUserChatMessage(messages []chatMessage) string {
	for index := len(messages) - 1; index >= 0; index-- {
		if messages[index].role == "user" {
			return messages[index].content
		}
	}
	return ""
}

func prepareAITurnMessages(history []chatMessage, maxMessages, maxRunes int) []map[string]string {
	merged := make([]chatMessage, 0, len(history))
	for _, entry := range history {
		if entry.localOnly {
			continue
		}
		text := strings.TrimSpace(entry.content)
		if text == "" {
			continue
		}
		role := entry.role
		if role != "user" && role != "assistant" {
			continue
		}
		if len(merged) > 0 && merged[len(merged)-1].role == role {
			merged[len(merged)-1].content += "\n\n" + text
		} else {
			merged = append(merged, chatMessage{role: role, content: text})
		}
	}
	if maxMessages > 0 && len(merged) > maxMessages {
		merged = merged[len(merged)-maxMessages:]
	}
	out := make([]map[string]string, 0, len(merged))
	for _, entry := range merged {
		content := truncateRunes(entry.content, maxRunes)
		out = append(out, map[string]string{"role": entry.role, "content": content})
	}
	return out
}

func truncateRunes(value string, limit int) string {
	if limit <= 0 {
		return value
	}
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	if limit <= 1 {
		return string(runes[:limit])
	}
	return string(runes[:limit-1]) + "…"
}

func containsImage(images []string, target string) bool {
	for _, image := range images {
		if image == target {
			return true
		}
	}
	return false
}

func (m appModel) resolveRunImage(message string) string {
	if image, matched := matchStagedImage(message, m.images); matched {
		return image
	}
	lower := strings.ToLower(strings.TrimSpace(message))
	if !genericRunReferencePattern.MatchString(lower) {
		return ""
	}
	if len(m.images) == 1 {
		return m.images[0]
	}
	if m.lastBuiltImage != "" && containsImage(m.images, m.lastBuiltImage) && specificBuiltReferencePattern.MatchString(lower) {
		return m.lastBuiltImage
	}
	return ""
}

func isDirectRunRequest(message string) bool {
	value := strings.ToLower(strings.TrimSpace(message))
	for _, prefix := range []string{"how ", "is it possible", "can it ", "could it ", "would it ", "what ", "why "} {
		if strings.HasPrefix(value, prefix) {
			return false
		}
	}
	return directRunRequestPattern.MatchString(value)
}

func wantsRunOrLink(message string) bool {
	value := strings.ToLower(strings.TrimSpace(message))
	for _, prefix := range []string{"how ", "is it possible", "can it ", "could it ", "would it ", "what ", "why "} {
		if strings.HasPrefix(value, prefix) {
			return false
		}
	}
	return wantsRunOrLinkPattern.MatchString(value)
}

func matchStagedImage(message string, images []string) (string, bool) {
	if len(images) == 0 {
		return "", false
	}
	message = strings.ToLower(message)
	tokens := imageMentionTokenPattern.FindAllString(message, -1)
	for _, image := range images {
		for _, token := range tokens {
			if token == strings.ToLower(image) {
				return image, true
			}
		}
	}
	var aliasMatch string
	for _, image := range images {
		for _, token := range tokens {
			for _, part := range strings.FieldsFunc(strings.ToLower(image), func(character rune) bool {
				return character == '-' || character == '_' || character == '.'
			}) {
				if token == part {
					if aliasMatch != "" && aliasMatch != image {
						return "", false
					}
					aliasMatch = image
				}
			}
		}
	}
	if aliasMatch != "" {
		return aliasMatch, true
	}
	bestImage, bestScore, secondScore := "", 0.0, 0.0
	for _, image := range images {
		name := strings.ToLower(image)
		for _, token := range tokens {
			score := imageNameSimilarity(name, token)
			if score > bestScore {
				secondScore = bestScore
				bestImage, bestScore = image, score
			} else if score > secondScore {
				secondScore = score
			}
		}
	}
	if bestScore < 0.80 || bestScore-secondScore < 0.08 {
		return "", false
	}
	return bestImage, true
}

func imageNameSimilarity(image, token string) float64 {
	if image == token {
		return 1
	}
	longer, shorter := image, token
	if len(longer) < len(shorter) {
		longer, shorter = shorter, longer
	}
	if len(longer) == 0 {
		return 0
	}
	previous := make([]int, len(shorter)+1)
	current := make([]int, len(shorter)+1)
	for index := range previous {
		previous[index] = index
	}
	for i := 1; i <= len(longer); i++ {
		current[0] = i
		for j := 1; j <= len(shorter); j++ {
			cost := 0
			if longer[i-1] != shorter[j-1] {
				cost = 1
			}
			current[j] = min(previous[j]+1, current[j-1]+1, previous[j-1]+cost)
		}
		previous, current = current, previous
	}
	return 1 - float64(previous[len(shorter)])/float64(len(longer))
}

func tickAIThinking() tea.Cmd {
	return tea.Tick(110*time.Millisecond, func(time.Time) tea.Msg { return aiThinkingTickMsg{} })
}

func (m appModel) buildAIImage() tea.Cmd {
	repository := strings.TrimSpace(os.Getenv("MINIDOCK_REPO"))
	if repository == "" {
		if executable, err := os.Executable(); err == nil {
			repository = filepath.Dir(filepath.Dir(executable))
		}
	}
	option := m.aiPlan.Options[m.aiSelected]
	projectDir := strings.TrimSpace(m.aiFields[0])
	if projectDir == "" {
		projectDir = "."
	}
	args := []string{"build", "-t", m.aiImageName, projectDir}
	switch option.ID {
	case "build", "angular-build", "go-build", "maven-build", "dotnet-build", "python-build":
	case "package-existing-dist":
		args = []string{"build", "--from-dist", "-t", m.aiImageName, projectDir}
	case "package-existing-jar":
		args = []string{"build", "--from-jar", "-t", m.aiImageName, projectDir}
	default:
		return func() tea.Msg { return aiBuildMsg{err: errors.New("selected recipe is not supported")} }
	}
	ctx, cancel := context.WithCancel(context.Background())
	command := exec.CommandContext(ctx, filepath.Join(repository, "bin", "minidock"), args...)
	command.Env = replaceEnv(os.Environ(), "MINIDOCK_API_URL", m.apiURL)
	command.Env = replaceEnv(command.Env, "MINIDOCK_REPO", repository)
	return func() tea.Msg {
		stdout, err := command.StdoutPipe()
		if err != nil {
			cancel()
			return aiBuildMsg{err: err}
		}
		stderr, err := command.StderrPipe()
		if err != nil {
			cancel()
			return aiBuildMsg{err: err}
		}
		session := &buildSession{events: make(chan buildEvent, 512), cancel: cancel, ctx: ctx}
		if err := command.Start(); err != nil {
			cancel()
			return aiBuildMsg{err: err}
		}
		var stdoutData bytes.Buffer
		var readers sync.WaitGroup
		readers.Add(2)
		go streamBuildOutput(stdout, session, &stdoutData, &readers)
		go streamBuildOutput(stderr, session, nil, &readers)
		go func() {
			readers.Wait()
			waitErr := command.Wait()
			var staged struct {
				Path string `json:"path"`
			}
			_ = json.Unmarshal(stdoutData.Bytes(), &staged)
			select {
			case session.events <- buildEvent{path: staged.Path, err: waitErr, done: true}:
			case <-session.ctx.Done():
			}
			close(session.events)
		}()
		return aiBuildStartedMsg{session: session}
	}
}

func streamBuildOutput(reader io.Reader, session *buildSession, captured *bytes.Buffer, readers *sync.WaitGroup) {
	defer readers.Done()
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if captured != nil {
			captured.WriteString(line)
			captured.WriteByte('\n')
		}
		select {
		case session.events <- buildEvent{line: line}:
		case <-sessionDone(session):
			return
		}
	}
	if err := scanner.Err(); err != nil {
		select {
		case session.events <- buildEvent{line: "output reader: " + err.Error()}:
		case <-sessionDone(session):
		}
	}
}

func sessionDone(session *buildSession) <-chan struct{} {
	return session.ctx.Done()
}

func pollBuild(session *buildSession) tea.Cmd {
	return tea.Tick(120*time.Millisecond, func(time.Time) tea.Msg { return aiBuildPollMsg{session: session} })
}

func replaceEnv(environment []string, name, value string) []string {
	prefix := name + "="
	filtered := make([]string, 0, len(environment)+1)
	for _, entry := range environment {
		if !strings.HasPrefix(entry, prefix) {
			filtered = append(filtered, entry)
		}
	}
	return append(filtered, prefix+value)
}

func (m *appModel) clampSelection() {
	count := len(m.images)
	switch m.screen {
	case screenHome:
		count = 6
	case screenContainers, screenDetails:
		count = len(m.containers)
	}
	if count == 0 {
		m.selected = 0
	} else if m.selected >= count {
		m.selected = count - 1
	}
}

func (m appModel) fetchOverview(manual ...bool) tea.Cmd {
	return func() tea.Msg {
		manualRefresh := len(manual) > 0 && manual[0]
		var images []string
		if err := apiRequest(m.apiURL, http.MethodGet, "/api/v1/images", nil, &images); err != nil {
			return overviewMsg{err: err, manual: manualRefresh}
		}
		var containers []containerView
		if err := apiRequest(m.apiURL, http.MethodGet, "/api/v1/containers?all=true", nil, &containers); err != nil {
			return overviewMsg{err: err, manual: manualRefresh}
		}
		return overviewMsg{images: images, containers: containers, manual: manualRefresh}
	}
}

func tickRefresh() tea.Cmd {
	return tea.Tick(5*time.Second, func(now time.Time) tea.Msg { return refreshTick(now) })
}

func tickStartupPoll() tea.Cmd {
	return tea.Tick(400*time.Millisecond, func(time.Time) tea.Msg { return startupPollTickMsg{} })
}

func (m appModel) startImage(image string) tea.Cmd {
	request := map[string]any{"image": image, "network": true, "attach": false, "tty": false}
	return func() tea.Msg {
		var created containerView
		if err := apiRequest(m.apiURL, http.MethodPost, "/api/v1/containers", request, &created); err != nil {
			return appResultMsg{action: "created", err: err}
		}
		return appResultMsg{action: "created", container: &created}
	}
}

func (m appModel) startImages(images []string) tea.Cmd {
	targets := append([]string(nil), images...)
	return func() tea.Msg {
		var createdList []*containerView
		var errs []error
		for _, image := range targets {
			request := map[string]any{"image": image, "network": true, "attach": false, "tty": false}
			var created containerView
			if err := apiRequest(m.apiURL, http.MethodPost, "/api/v1/containers", request, &created); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", image, err))
				continue
			}
			createdList = append(createdList, &created)
		}
		return appBatchCreatedMsg{created: createdList, errs: errs}
	}
}

func (m appModel) createAIPlannedContainer() tea.Cmd {
	if m.aiRunPlan == nil {
		return func() tea.Msg {
			return appResultMsg{action: "created", err: errors.New("there is no reviewed run plan")}
		}
	}
	plan := *m.aiRunPlan
	request := map[string]any{
		"image": plan.Image, "command": plan.Command,
		"network": true, "attach": false, "tty": false,
	}
	if plan.ContainerPort != nil {
		request["container_port"] = *plan.ContainerPort
	}
	return func() tea.Msg {
		var created containerView
		if err := apiRequest(m.apiURL, http.MethodPost, "/api/v1/containers", request, &created); err != nil {
			return appResultMsg{action: "created", err: err}
		}
		return appResultMsg{action: "created", container: &created}
	}
}

func (m appModel) stopContainer(id string) tea.Cmd {
	return func() tea.Msg {
		var stopped containerView
		path := "/api/v1/containers/" + url.PathEscape(id)
		if err := apiRequest(m.apiURL, http.MethodDelete, path, nil, &stopped); err != nil {
			return appResultMsg{action: "stopped", err: err}
		}
		return appResultMsg{action: "stopped", container: &stopped}
	}
}

func (m appModel) deleteContainer(id string) tea.Cmd {
	path := "/api/v1/containers/" + url.PathEscape(id) + "/record"
	return func() tea.Msg {
		if err := apiRequest(m.apiURL, http.MethodDelete, path, nil, nil); err != nil {
			return appResultMsg{action: "deleted", id: id, err: err}
		}
		return appResultMsg{action: "deleted", id: id}
	}
}

func (m appModel) deleteImage(image string) tea.Cmd {
	return func() tea.Msg {
		path := "/api/v1/images/" + url.PathEscape(image)
		if err := apiRequest(m.apiURL, http.MethodDelete, path, nil, nil); err != nil {
			return appResultMsg{action: "image-deleted", id: image, err: err}
		}
		return appResultMsg{action: "image-deleted", id: image}
	}
}

func (m appModel) fetchDetails(id string) tea.Cmd {
	return func() tea.Msg {
		var detail containerView
		if err := apiRequest(m.apiURL, http.MethodGet, "/api/v1/containers/"+url.PathEscape(id), nil, &detail); err != nil {
			return appResultMsg{action: "details", err: err}
		}
		return appResultMsg{action: "details", container: &detail}
	}
}

func (m appModel) fetchLogs(id string) tea.Cmd {
	return func() tea.Msg {
		path := "/api/v1/containers/" + url.PathEscape(id) + "/logs?offset=0&limit=65536"
		request, err := http.NewRequest(http.MethodGet, m.apiURL+path, nil)
		if err != nil {
			return appResultMsg{action: "logs", err: err}
		}
		response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
		if err != nil {
			return appResultMsg{action: "logs", err: err}
		}
		defer response.Body.Close()
		data, err := io.ReadAll(io.LimitReader(response.Body, 65536))
		if err != nil {
			return appResultMsg{action: "logs", err: err}
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return appResultMsg{action: "logs", err: fmt.Errorf("API %s: %s", response.Status, strings.TrimSpace(string(data)))}
		}
		return appResultMsg{action: "logs", logs: string(data)}
	}
}

func apiRequest(base, method, path string, body any, output any) error {
	var source io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		source = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(method, base+path, source)
	if err != nil {
		return err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
	if err != nil {
		return fmt.Errorf("MiniDock API unavailable: %w", err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var problem struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &problem)
		if problem.Error != "" {
			return errors.New(problem.Error)
		}
		return fmt.Errorf("MiniDock API returned %s: %s", response.Status, strings.TrimSpace(string(data)))
	}
	if output == nil || len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, output)
}

func (m appModel) View() string {
	if m.screen == screenAIBuild {
		return m.renderAIChatView()
	}
	var out strings.Builder
	if m.notice != "" {
		out.WriteString(goodStyle.Render("  ✓ "+clean(m.notice)) + "\n\n")
	}
	if m.errText != "" {
		out.WriteString(badStyle.Render("  ! "+clean(m.errText)) + "\n\n")
	}
	if (m.busy && m.screen != screenBuildProgress) || m.loading {
		out.WriteString(infoStyle.Render("  Working…") + "\n\n")
	}

	switch m.screen {
	case screenHome:
		out.WriteString(m.renderHomeView())
	case screenImages:
		out.WriteString(brandStyle.Render("  SELECT AN IMAGE TO RUN") + "\n")
		out.WriteString(mutedStyle.Render("  Selecting an image starts a new container from it.") + "\n\n")
		if len(m.images) == 0 {
			out.WriteString(mutedStyle.Render("  No images staged yet. Build one with the CLI."))
		}
		for index, image := range m.images {
			marker, style := "  ", optionStyle
			if index == m.selected {
				marker, style = "▸ ", selectedStyle
			}
			out.WriteString("  " + style.Render(marker+image) + "\n")
		}
		if m.imageDeleteConfirm != "" {
			out.WriteString("\n" + badStyle.Render("  Permanently delete "+clean(m.imageDeleteConfirm)+"? Press y/Enter to confirm or n/Esc to cancel."))
		} else {
			out.WriteString("\n" + mutedStyle.Render("  Enter start selected · d delete · r refresh · Esc back"))
		}
	case screenContainers:
		out.WriteString(brandStyle.Render("  CONTAINERS") + "\n\n")
		if len(m.containers) == 0 {
			out.WriteString(mutedStyle.Render("  No containers recorded."))
		}
		for index, container := range m.containers {
			marker, style := "  ", optionStyle
			if index == m.selected {
				marker, style = "▸ ", selectedStyle
			}
			status := statusStyle(container.Status).Render(container.Status)
			pid := "—"
			if container.PID != nil {
				pid = fmt.Sprint(*container.PID)
			}
			line := fmt.Sprintf("  %s%s  %s  %s  pid %s  %s", marker, style.Render(container.ID),
				container.Image, status, pid, container.NetworkIP)
			if container.ContainerPort != nil && container.PublishedPort != nil && isActiveStatus(container.Status) {
				line += fmt.Sprintf("  app :%d → localhost:%d", *container.ContainerPort, *container.PublishedPort)
				if container.PortReady {
					line += fmt.Sprintf("  http://127.0.0.1:%d", *container.PublishedPort)
				} else {
					line += "  (checking HTTP)"
				}
			}
			out.WriteString(line + "\n")
		}
		out.WriteString("\n" + mutedStyle.Render("  Enter details · s stop · d permanently delete · n run · r refresh · Esc back"))
	case screenAIBuild:
		// Handled by renderAIChatView at the top of View.
	case screenBuildProgress:
		if !m.buildDone {
			frames := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
			frame := frames[(time.Now().UnixMilli()/120)%int64(len(frames))]
			out.WriteString(infoStyle.Render("  "+frame+" Building image "+m.aiImageName+"…") + "\n")
			out.WriteString(mutedStyle.Render("  "+buildProgressPhase(m.buildLogs)+" · live build output") + "\n\n")
		} else if m.buildErr != "" {
			out.WriteString(badStyle.Render("  ✗ Image build failed") + "\n")
			out.WriteString(badStyle.Render("  "+clean(m.buildErr)) + "\n\n")
		} else {
			out.WriteString(goodStyle.Render("  ✓ Image built successfully") + "\n")
			if m.buildPath != "" {
				out.WriteString(mutedStyle.Render("  Saved at "+clean(m.buildPath)) + "\n")
			}
			out.WriteString("\n" + brandStyle.Render("  What would you like to do next?") + "\n\n")
		}
		linesToShow := max(1, m.height-13)
		start := max(0, len(m.buildLogs)-linesToShow)
		logWidth := max(24, m.width-4)
		for _, line := range m.buildLogs[start:] {
			out.WriteString("  " + truncate(clean(line), logWidth) + "\n")
		}
		if !m.buildDone && len(m.buildLogs) == 0 {
			out.WriteString(mutedStyle.Render("  Preparing build tools and collecting output…") + "\n")
		}
		if m.buildDone {
			out.WriteString("\n")
			for index, option := range m.nextBuildOptions() {
				marker, style := "  ", optionStyle
				if index == m.nextSelected {
					marker, style = "▸ ", selectedStyle
				}
				out.WriteString("  " + style.Render(marker+option) + "\n")
			}
			out.WriteString("\n" + mutedStyle.Render("  ↑/↓ choose · Enter select · q exit MiniDock"))
		} else {
			out.WriteString("\n" + mutedStyle.Render("  Build in progress… please wait"))
		}
	case screenDetails:
		if m.detail != nil {
			out.WriteString(brandStyle.Render("  CONTAINER DETAILS") + "\n\n")
			out.WriteString(fmt.Sprintf("  %s  %s\n", mutedStyle.Render("ID"), infoStyle.Render(m.detail.ID)))
			out.WriteString(fmt.Sprintf("  %s  %s\n", mutedStyle.Render("Image"), m.detail.Image))
			out.WriteString(fmt.Sprintf("  %s  %s\n", mutedStyle.Render("Status"), statusStyle(m.detail.Status).Render(m.detail.Status)))
			out.WriteString(fmt.Sprintf("  %s  %s\n", mutedStyle.Render("Command"), strings.Join(m.detail.Command, " ")))
			if m.detail.ContainerPort != nil && m.detail.PublishedPort != nil && isActiveStatus(m.detail.Status) {
				out.WriteString(fmt.Sprintf("  %s  container :%d → localhost:%d\n",
					mutedStyle.Render("Port mapping"), *m.detail.ContainerPort, *m.detail.PublishedPort))
				if m.detail.PortReady {
					out.WriteString(fmt.Sprintf("  %s  http://127.0.0.1:%d\n",
						mutedStyle.Render("App URL"), *m.detail.PublishedPort))
				} else {
					out.WriteString(mutedStyle.Render("  Reachability  waiting for an HTTP response\n"))
				}
			}
			pid := "—"
			if m.detail.PID != nil {
				pid = fmt.Sprint(*m.detail.PID)
			}
			out.WriteString(fmt.Sprintf("  %s  %s / %s\n", mutedStyle.Render("PID / IP"), pid, m.detail.NetworkIP))
			if m.detail.Error != "" {
				out.WriteString(badStyle.Render("  Error: "+m.detail.Error) + "\n")
			}
		}
		out.WriteString("\n" + mutedStyle.Render("  l logs · s stop · d permanently delete · r refresh · Esc back"))
	case screenLogs:
		out.WriteString(brandStyle.Render("  CONTAINER LOGS") + "\n\n")
		lines := strings.Split(m.logs, "\n")
		start := m.logOffset
		end := start + max(1, m.height-8)
		if end > len(lines) {
			end = len(lines)
		}
		for _, line := range lines[start:end] {
			out.WriteString(clean(line) + "\n")
		}
		out.WriteString("\n" + mutedStyle.Render("  ↑/↓ scroll · Esc back"))
	}
	if m.confirmStop {
		out.WriteString("\n\n" + badStyle.Render("  Stop this container? Press y to confirm or n to cancel."))
	}
	if m.confirmDelete {
		out.WriteString("\n\n" + badStyle.Render("  Permanently delete container "+m.deleteID+" and its saved files? Press y to confirm or n to cancel."))
	}
	return out.String() + "\n"
}

func homeCardBorderColor() lipgloss.TerminalColor {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return lipgloss.NoColor{}
	}
	return lipgloss.Color("5")
}

func homeCardStyle(width int) lipgloss.Style {
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(homeCardBorderColor()).
		Padding(0, 1).
		Width(max(14, width-2))
}

func (m appModel) renderHomeView() string {
	totalWidth := m.width - 4
	if m.width <= 0 {
		totalWidth = 76
	}
	if totalWidth < 36 {
		totalWidth = 36
	}

	running := m.runningContainerCount()
	runningDot := mutedStyle.Render("●")
	runningVal := optionStyle.Render(fmt.Sprintf("%d active", running))
	if running > 0 {
		runningDot = goodStyle.Render("●")
		runningVal = goodStyle.Render(fmt.Sprintf("%d active", running))
	}

	panelBorder := lipgloss.Color("#334155")
	makeCard := func(title, body string, width int) string {
		return homeCardStyle(width).Render(mutedStyle.Render(title) + "\n" + body)
	}

	var cardsRow string
	if totalWidth >= 60 {
		cardWidth := (totalWidth - 4) / 3
		c1 := makeCard("IMAGES", infoStyle.Render(fmt.Sprintf("%d staged", len(m.images))), cardWidth)
		c2 := makeCard("RUNNING", runningDot+" "+runningVal, cardWidth)
		c3 := makeCard("CONTAINERS", optionStyle.Render(fmt.Sprintf("%d total", len(m.containers))), totalWidth-2*cardWidth-4)
		cardsRow = lipgloss.JoinHorizontal(lipgloss.Top, c1, "  ", c2, "  ", c3)
	} else {
		c1 := makeCard("IMAGES", infoStyle.Render(fmt.Sprintf("%d staged", len(m.images))), totalWidth)
		c2 := makeCard("RUNNING", runningDot+" "+runningVal, totalWidth)
		c3 := makeCard("CONTAINERS", optionStyle.Render(fmt.Sprintf("%d total", len(m.containers))), totalWidth)
		cardsRow = lipgloss.JoinVertical(lipgloss.Left, c1, c2, c3)
	}

	items := []struct {
		label string
		key   string
	}{
		{"Containers", "c"},
		{"Images", "i"},
		{"Run a container", "n"},
		{"Work With Docker AI", "b"},
		{"Refresh", "r"},
		{"Close dashboard", "q"},
	}

	actionsWidth := totalWidth
	workspaceWidth := totalWidth
	split := totalWidth >= 68
	if split {
		actionsWidth = max(30, totalWidth*44/100)
		workspaceWidth = max(30, totalWidth-actionsWidth-2)
	}

	innerActionWidth := max(22, actionsWidth-4)
	var actionLines []string
	actionLines = append(actionLines, brandStyle.Render("ACTIONS"))
	for index, item := range items {
		marker := "  "
		style := optionStyle
		if index == m.selected {
			marker, style = "▸ ", selectedStyle
		}
		keyTag := "[" + item.key + "]"
		gap := max(1, innerActionWidth-len([]rune(marker+item.label))-len(keyTag))
		line := style.Render(marker+item.label) + strings.Repeat(" ", gap) + mutedStyle.Render(keyTag)
		actionLines = append(actionLines, line)
	}

	innerWorkspaceWidth := max(22, workspaceWidth-4)
	var wsLines []string
	wsLines = append(wsLines, infoStyle.Render("LIVE WORKSPACE"))
	shownActive := 0
	for _, c := range m.containers {
		if !isActiveStatus(c.Status) {
			continue
		}
		imageLabel := truncate(clean(c.Image), max(8, innerWorkspaceWidth-28))
		line := goodStyle.Render("● ") + optionStyle.Render(imageLabel)
		if c.ContainerPort != nil && c.PublishedPort != nil {
			avail := max(10, innerWorkspaceWidth-len([]rune(imageLabel))-2)
			if c.PortReady {
				urlText := truncate(fmt.Sprintf(" → http://127.0.0.1:%d", *c.PublishedPort), avail)
				line += blueStyle.Render(urlText)
			} else {
				urlText := fmt.Sprintf(" → http://127.0.0.1:%d", *c.PublishedPort)
				if len([]rune(urlText+" (starting…)")) <= avail {
					line += blueStyle.Render(urlText) + mutedStyle.Render(" (starting…)")
				} else {
					line += blueStyle.Render(truncate(urlText, avail))
				}
			}
		} else {
			line += mutedStyle.Render(" (" + truncate(clean(c.ID), 8) + ")")
		}
		wsLines = append(wsLines, line)
		shownActive++
	}
	if shownActive == 0 {
		wsLines = append(wsLines, mutedStyle.Render("No containers running right now"))
	}
	for len(wsLines) < 5 {
		wsLines = append(wsLines, "")
	}
	if len(m.images) == 0 {
		wsLines = append(wsLines, mutedStyle.Render("Staged: none yet"))
	} else {
		shown := m.images
		suffix := ""
		if len(shown) > 3 {
			shown = shown[:3]
			suffix = fmt.Sprintf(" +%d", len(m.images)-3)
		}
		wsLines = append(wsLines, mutedStyle.Render("Staged: ")+optionStyle.Render(truncate(strings.Join(shown, ", ")+suffix, max(10, innerWorkspaceWidth-8))))
	}
	wsLines = append(wsLines, mutedStyle.Render("Tip: press b to build or run with AI"))

	panelHeight := max(len(actionLines), len(wsLines))
	for len(actionLines) < panelHeight {
		actionLines = append(actionLines, "")
	}
	for len(wsLines) < panelHeight {
		wsLines = append(wsLines, "")
	}

	actionsBox := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(panelBorder).
		Padding(0, 1).
		Width(max(24, actionsWidth-2)).
		Render(strings.Join(actionLines, "\n"))
	workspaceBox := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(panelBorder).
		Padding(0, 1).
		Width(max(24, workspaceWidth-2)).
		Render(strings.Join(wsLines, "\n"))

	var panels string
	if split {
		panels = lipgloss.JoinHorizontal(lipgloss.Top, actionsBox, "  ", workspaceBox)
	} else {
		panels = lipgloss.JoinVertical(lipgloss.Left, actionsBox, workspaceBox)
	}

	block := lipgloss.JoinVertical(lipgloss.Left, cardsRow, "", panels)
	indented := lipgloss.NewStyle().MarginLeft(2).Render(block)
	footer := mutedStyle.Render("  ↑/↓ navigate · Enter select · i images · c containers · n run · b Docker AI · r refresh · q close")
	return indented + "\n\n" + footer
}

func uiColor(hex string) lipgloss.TerminalColor {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return lipgloss.NoColor{}
	}
	return lipgloss.Color(hex)
}

func cleanMultiline(value any) string {
	if value == nil {
		return "—"
	}
	text := strings.ReplaceAll(fmt.Sprint(value), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return strings.Map(func(r rune) rune {
		if r == '\n' {
			return r
		}
		if r < 32 || (r >= 0x7f && r <= 0x9f) {
			return ' '
		}
		return r
	}, text)
}

func tailRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	if limit == 1 {
		return "…"
	}
	return "…" + string(runes[len(runes)-(limit-1):])
}

func chatUserName() string {
	userName := strings.TrimSpace(os.Getenv("SUDO_USER"))
	if userName == "" {
		userName = strings.TrimSpace(os.Getenv("USER"))
	}
	if userName == "" {
		userName = "You"
	}
	return truncate(clean(userName), 24)
}

func highlightChatLine(line string) string {
	urlStyle := lipgloss.NewStyle().Bold(true).Underline(true).Foreground(uiColor("#48d9ff"))
	matches := aiRunURLPattern.FindAllStringIndex(line, -1)
	if len(matches) == 0 {
		return optionStyle.Render(line)
	}
	var out strings.Builder
	cursor := 0
	for _, span := range matches {
		if span[0] > cursor {
			out.WriteString(optionStyle.Render(line[cursor:span[0]]))
		}
		rawURL := line[span[0]:span[1]]
		trimmed := strings.TrimRight(rawURL, ".,;)]")
		suffix := rawURL[len(trimmed):]
		out.WriteString(urlStyle.Render(trimmed))
		if suffix != "" {
			out.WriteString(optionStyle.Render(suffix))
		}
		cursor = span[1]
	}
	if cursor < len(line) {
		out.WriteString(optionStyle.Render(line[cursor:]))
	}
	return out.String()
}

func formatAIMessageBody(content string) string {
	lines := strings.Split(cleanMultiline(content), "\n")
	formatted := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		indent := line[:len(line)-len(trimmed)]
		if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
			formatted = append(formatted, indent+infoStyle.Render("• ")+highlightChatLine(trimmed[2:]))
			continue
		}
		formatted = append(formatted, highlightChatLine(line))
	}
	return strings.Join(formatted, "\n")
}

func maxLineWidth(text string) int {
	widest := 0
	for _, line := range strings.Split(text, "\n") {
		if width := lipgloss.Width(line); width > widest {
			widest = width
		}
	}
	return widest
}

func renderUserBubble(userName, content string, innerWidth int) string {
	maxBubble := max(20, min(innerWidth, innerWidth*78/100))
	maxTextWidth := max(12, maxBubble-4)
	wrapped := lipgloss.NewStyle().Width(maxTextWidth).Render(cleanMultiline(content))
	textWidth := min(maxTextWidth, max(8, max(lipgloss.Width(userName), maxLineWidth(wrapped))))
	bubble := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(uiColor("#c78bff")).
		Padding(0, 1).
		Width(textWidth + 2).
		Render(optionStyle.Render(wrapped))
	header := userNameStyle.Render(userName)
	return lipgloss.PlaceHorizontal(innerWidth, lipgloss.Right, header) + "\n" +
		lipgloss.PlaceHorizontal(innerWidth, lipgloss.Right, bubble)
}

func renderAIMessageBlock(entry chatMessage, innerWidth int) string {
	aiOuterMax := max(24, min(innerWidth, innerWidth*92/100))
	header := aiNameStyle.Render("✦ MiniDock AI")
	accent := uiColor("#48d9ff")
	if entry.localOnly {
		header = badStyle.Render("! MiniDock Notice")
		accent = uiColor("#ff6678")
	}
	body := lipgloss.NewStyle().
		Border(lipgloss.ThickBorder(), false, false, false, true).
		BorderForeground(accent).
		PaddingLeft(1).
		Width(max(20, aiOuterMax-1)).
		Render(formatAIMessageBody(entry.content))
	return header + "\n" + body
}

func renderAIThinkingBlock(frame, innerWidth int) string {
	frames := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	spinner := frames[frame%len(frames)]
	aiOuterMax := max(24, min(innerWidth, innerWidth*92/100))
	header := aiNameStyle.Render("✦ MiniDock AI")
	body := lipgloss.NewStyle().
		Border(lipgloss.ThickBorder(), false, false, false, true).
		BorderForeground(uiColor("#48d9ff")).
		PaddingLeft(1).
		Width(max(20, aiOuterMax-1)).
		Render(infoStyle.Render(spinner + " Thinking through your request…"))
	return header + "\n" + body
}

func (m appModel) renderAIChatHeader(totalWidth int) string {
	left := brandStyle.Render("◆ MINIDOCK  DOCKER AI")
	var status string
	switch {
	case m.aiPending:
		frames := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
		status = infoStyle.Render(frames[m.aiThinkingFrame%len(frames)] + " Thinking…")
	case m.busy:
		status = infoStyle.Render("● Working…")
	case m.online || m.width == 0:
		status = goodStyle.Render("● Ready")
	default:
		status = badStyle.Render("● Offline")
	}
	meta := mutedStyle.Render(fmt.Sprintf("%d staged · %d running", len(m.images), m.runningContainerCount()))
	right := status
	if totalWidth >= 64 {
		right = meta + mutedStyle.Render("  ·  ") + status
	}
	gap := totalWidth - lipgloss.Width(left) - lipgloss.Width(right)
	if gap >= 2 {
		return left + strings.Repeat(" ", gap) + right
	}
	return truncate(clean(left+"  "+right), totalWidth)
}

func (m appModel) renderAIChatContextBar(totalWidth int) string {
	panelBorder := uiColor("#334155")
	focusBorder := uiColor("#48d9ff")

	folderBorder := panelBorder
	folderMarker := "  "
	if m.aiFocus == 0 {
		folderBorder = focusBorder
		folderMarker = selectedStyle.Render("▸ ")
	}

	split := totalWidth >= 68
	folderWidth := totalWidth
	workspaceWidth := 0
	if split {
		folderWidth = max(34, totalWidth*58/100)
		workspaceWidth = max(24, totalWidth-folderWidth-2)
	}

	folderInner := max(18, folderWidth-4)
	label := mutedStyle.Render("Project folder: ")
	if folderInner < 32 {
		label = mutedStyle.Render("Folder: ")
	}
	avail := max(8, folderInner-lipgloss.Width(folderMarker)-lipgloss.Width(label)-1)
	rawPath := strings.TrimSpace(m.aiFields[0])
	var pathText string
	if rawPath == "" {
		placeholder := mutedStyle.Render(truncate(". (current directory)", avail))
		if m.aiFocus == 0 && !m.aiPending {
			pathText = selectedStyle.Render("▌") + placeholder
		} else {
			pathText = placeholder
		}
	} else {
		typed := optionStyle.Render(tailRunes(clean(m.aiFields[0]), avail))
		if m.aiFocus == 0 && !m.aiPending {
			typed += selectedStyle.Render("▌")
		}
		pathText = typed
	}
	folderBox := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(folderBorder).
		Padding(0, 1).
		Width(max(20, folderWidth-2)).
		Render(folderMarker + label + pathText)

	if !split {
		return folderBox
	}

	wsInner := max(16, workspaceWidth-4)
	wsLine := mutedStyle.Render(truncate(fmt.Sprintf("%d staged · %d active", len(m.images), m.runningContainerCount()), wsInner))
	for _, c := range m.containers {
		if !isActiveStatus(c.Status) {
			continue
		}
		if c.ContainerPort != nil && c.PublishedPort != nil {
			prefix := goodStyle.Render("● ") + optionStyle.Render(truncate(clean(c.Image), max(6, wsInner-18)))
			portText := fmt.Sprintf(" → :%d", *c.PublishedPort)
			if c.PortReady {
				wsLine = prefix + blueStyle.Render(portText)
			} else {
				wsLine = prefix + mutedStyle.Render(portText)
			}
		} else {
			wsLine = goodStyle.Render("● ") + optionStyle.Render(truncate(clean(c.Image)+" ("+clean(c.ID)+")", max(6, wsInner-2)))
		}
		break
	}
	wsBox := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(panelBorder).
		Padding(0, 1).
		Width(max(18, workspaceWidth-2)).
		Render(wsLine)
	return lipgloss.JoinHorizontal(lipgloss.Top, folderBox, "  ", wsBox)
}

func (m appModel) renderAIChatHint(totalWidth int) string {
	switch {
	case m.errText != "":
		return badStyle.Render(truncate("! "+clean(m.errText), totalWidth))
	case m.aiPlan != nil:
		name := clean(m.aiImageName)
		if name == "" {
			name = "project"
		}
		return goodStyle.Render("✦ Plan ready") + mutedStyle.Render(truncate(" for "+name+" · Reply yes to build or describe changes", max(10, totalWidth-12)))
	case m.aiRunPlan != nil:
		return goodStyle.Render("✦ Launch ready") + mutedStyle.Render(truncate(" for "+clean(m.aiRunPlan.Image)+" · Reply yes to start", max(10, totalWidth-14)))
	case m.notice != "":
		return goodStyle.Render(truncate("✓ "+clean(m.notice), totalWidth))
	default:
		return ""
	}
}

func (m appModel) renderAIComposer(totalWidth int) string {
	composerBorder := uiColor("#334155")
	prompt := mutedStyle.Render("› ")
	if m.aiFocus == 1 {
		composerBorder = uiColor("#48d9ff")
		prompt = selectedStyle.Render("› ")
	}
	innerWidth := max(20, totalWidth-4)
	textWidth := max(14, innerWidth-2)

	var body string
	switch {
	case m.aiPending:
		body = prompt + mutedStyle.Render(truncate("Waiting for Docker AI response…", textWidth))
	case m.busy:
		body = prompt + mutedStyle.Render(truncate("Starting container…", textWidth))
	case m.aiFields[1] == "":
		placeholder := mutedStyle.Render(truncate("Ask Docker AI to build, run, or explain…", max(8, textWidth-1)))
		if m.aiFocus == 1 {
			body = prompt + selectedStyle.Render("▌") + placeholder
		} else {
			body = prompt + placeholder
		}
	default:
		cursor := ""
		if m.aiFocus == 1 {
			cursor = selectedStyle.Render("▌")
		}
		wrapped := lipgloss.NewStyle().Width(textWidth).Render(optionStyle.Render(clean(m.aiFields[1])) + cursor)
		lines := strings.Split(wrapped, "\n")
		truncatedTop := false
		if len(lines) > 3 {
			lines = lines[len(lines)-3:]
			truncatedTop = true
		}
		for i := range lines {
			switch {
			case i == 0 && truncatedTop:
				lines[i] = mutedStyle.Render("… ") + lines[i]
			case i == 0:
				lines[i] = prompt + lines[i]
			default:
				lines[i] = "  " + lines[i]
			}
		}
		body = strings.Join(lines, "\n")
	}

	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(composerBorder).
		Padding(0, 1).
		Width(max(22, totalWidth-2)).
		Render(body)
}

type aiChatLayout struct {
	totalWidth      int
	headerLine      string
	contextBar      string
	hintLine        string
	composerBox     string
	footerLine      string
	addTopSpacer    bool
	chatInnerWidth  int
	transcriptLines []string
	viewportHeight  int
	showScrollBar   bool
	maxScroll       int
}

func (m appModel) computeAIChatLayout() aiChatLayout {
	totalWidth := m.width - 4
	if m.width <= 0 {
		totalWidth = 76
	}
	if totalWidth < 36 {
		totalWidth = 36
	}

	headerLine := m.renderAIChatHeader(totalWidth)
	contextBar := m.renderAIChatContextBar(totalWidth)
	hintLine := m.renderAIChatHint(totalWidth)
	composerBox := m.renderAIComposer(totalWidth)
	footerText := "Enter send · ↑ scroll chat · PgUp/PgDn page · Tab folder · Esc back"
	if m.aiFocus == aiFocusChat {
		footerText = "↑/↓ scroll · PgUp/PgDn page · Home/End top/bottom · Enter reply · Esc back"
	}
	if runeCount := len([]rune(m.aiFields[1])); runeCount > 1400 && m.aiFocus != aiFocusChat {
		footerText = fmt.Sprintf("%d/2000 · %s", runeCount, footerText)
	}
	footerLine := mutedStyle.Render(truncate(footerText, totalWidth))

	addTopSpacer := m.height == 0 || m.height >= 26
	nonChatLines := 2 + lipgloss.Height(headerLine) + lipgloss.Height(contextBar) + lipgloss.Height(composerBox) + lipgloss.Height(footerLine)
	if addTopSpacer {
		nonChatLines++
	}
	if hintLine != "" {
		nonChatLines += lipgloss.Height(hintLine)
	}

	chatInnerWidth := max(24, totalWidth-4)
	userName := chatUserName()
	blocks := make([]string, 0, len(m.aiMessages)+1)
	for _, entry := range m.aiMessages {
		if entry.role == "user" {
			blocks = append(blocks, renderUserBubble(userName, entry.content, chatInnerWidth))
		} else {
			blocks = append(blocks, renderAIMessageBlock(entry, chatInnerWidth))
		}
	}
	if m.aiPending {
		blocks = append(blocks, renderAIThinkingBlock(m.aiThinkingFrame, chatInnerWidth))
	}

	transcript := strings.Join(blocks, "\n\n")
	transcriptLines := strings.Split(strings.TrimRight(transcript, "\n"), "\n")

	viewportHeight := min(18, max(6, len(transcriptLines)))
	if m.height > 0 {
		viewportHeight = max(4, m.height-nonChatLines)
	}

	showScrollBar := viewportHeight >= 5 && (len(transcriptLines) > viewportHeight || m.aiFocus == aiFocusChat)
	contentHeight := viewportHeight
	if showScrollBar {
		contentHeight = viewportHeight - 1
	}
	maxScroll := max(0, len(transcriptLines)-contentHeight)

	return aiChatLayout{
		totalWidth:      totalWidth,
		headerLine:      headerLine,
		contextBar:      contextBar,
		hintLine:        hintLine,
		composerBox:     composerBox,
		footerLine:      footerLine,
		addTopSpacer:    addTopSpacer,
		chatInnerWidth:  chatInnerWidth,
		transcriptLines: transcriptLines,
		viewportHeight:  viewportHeight,
		showScrollBar:   showScrollBar,
		maxScroll:       maxScroll,
	}
}

func (m appModel) aiChatMaxScroll() int {
	return m.computeAIChatLayout().maxScroll
}

func (m appModel) aiChatPageStep() int {
	return max(4, m.computeAIChatLayout().viewportHeight-2)
}

func (m appModel) renderAIChatView() string {
	layout := m.computeAIChatLayout()

	var visible []string
	contentHeight := layout.viewportHeight
	if layout.showScrollBar {
		contentHeight = layout.viewportHeight - 1
	}
	scroll := min(max(0, m.aiScroll), layout.maxScroll)
	end := len(layout.transcriptLines) - scroll
	start := max(0, end-contentHeight)

	if layout.showScrollBar {
		var scrollLabel string
		if scroll > 0 {
			scrollLabel = fmt.Sprintf("↑ %d above · ↓ %d below · PgUp/PgDn", start, scroll)
		} else if start > 0 {
			scrollLabel = fmt.Sprintf("↑ %d earlier lines · ↑/PgUp to scroll", start)
		} else {
			scrollLabel = "At latest · ↓ or Enter to reply"
		}
		if m.aiFocus == aiFocusChat {
			badge := selectedStyle.Render("CHAT SCROLL")
			rightMax := max(10, layout.chatInnerWidth-lipgloss.Width(badge)-2)
			right := mutedStyle.Render(truncate(scrollLabel, rightMax))
			gap := max(1, layout.chatInnerWidth-lipgloss.Width(badge)-lipgloss.Width(right))
			visible = append(visible, badge+strings.Repeat(" ", gap)+right)
		} else {
			visible = append(visible, lipgloss.PlaceHorizontal(layout.chatInnerWidth, lipgloss.Right, mutedStyle.Render(truncate(scrollLabel, layout.chatInnerWidth))))
		}
	}
	visible = append(visible, layout.transcriptLines[start:end]...)

	if m.height > 0 {
		for len(visible) < layout.viewportHeight {
			visible = append(visible, "")
		}
	}

	chatBorder := uiColor("#334155")
	if m.aiFocus == aiFocusChat {
		chatBorder = uiColor("#48d9ff")
	}
	chatBox := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(chatBorder).
		Padding(0, 1).
		Width(max(26, layout.totalWidth-2)).
		Render(strings.Join(visible, "\n"))

	parts := []string{layout.headerLine}
	if layout.addTopSpacer {
		parts = append(parts, "")
	}
	parts = append(parts, layout.contextBar, chatBox)
	if layout.hintLine != "" {
		parts = append(parts, layout.hintLine)
	}
	parts = append(parts, layout.composerBox, layout.footerLine)

	rendered := lipgloss.NewStyle().MarginLeft(2).Render(lipgloss.JoinVertical(lipgloss.Left, parts...))
	if m.height > 0 {
		return rendered
	}
	return rendered + "\n"
}
