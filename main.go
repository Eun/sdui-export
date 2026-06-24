package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/urfave/cli/v2"
)

const (
	baseURL  = "https://api.sdui.app/v1/channels/chats"
	usersURL = "https://api.sdui.app/v1/users"
	loginURL = "https://api.sdui.app/v1/auth/login"
	leadsURL = "https://api.sdui.app/v1/leads"
)

// ── Time parsing ──────────────────────────────────────────────────────

var timeLayouts = []string{
	"2006-01-02T15:04:05-07:00",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04",
	"2006-01-02 15:04",
	"2006-01-02",
}

func parseTimestamp(s string) (time.Time, error) {
	for _, layout := range timeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse %q, accepted formats: 2006-01-02, 2006-01-02 15:04, 2006-01-02T15:04:05-07:00", s)
}

func parseMessageTime(s string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t, err = time.Parse("2006-01-02T15:04:05-07:00", s)
	}
	return t, err == nil
}

func filterByTime(messages []Message, start, end *time.Time) []Message {
	if start == nil && end == nil {
		return messages
	}
	filtered := make([]Message, 0, len(messages))
	for _, m := range messages {
		t, ok := parseMessageTime(m.CreatedAt)
		if !ok {
			continue
		}
		if start != nil && t.Before(*start) {
			continue
		}
		if end != nil && t.After(*end) {
			continue
		}
		filtered = append(filtered, m)
	}
	return filtered
}

// ── Auth ──────────────────────────────────────────────────────────────

func login(username, password, slink string) (string, error) {
	payload := map[string]interface{}{
		"identifier": username,
		"password":   password,
		"slink":      slink,
		"showError":  true,
		"token":      "",
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshaling login payload: %w", err)
	}

	client := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequest("POST", loginURL, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("creating login request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("executing login request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("reading login response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("login failed with status %d: %s", resp.StatusCode, string(respBody))
	}

	var loginResp struct {
		Data struct {
			TokenType   string `json:"token_type"`
			AccessToken string `json:"access_token"`
			ExpiresIn   int    `json:"expires_in"`
		} `json:"data"`
		Status string `json:"status"`
		Meta   struct {
			Errors []interface{} `json:"errors"`
		} `json:"meta"`
	}

	if err := json.Unmarshal(respBody, &loginResp); err != nil {
		return "", fmt.Errorf("decoding login response: %w", err)
	}

	if loginResp.Status != "SUCCESS" {
		return "", fmt.Errorf("login failed: status=%s, errors=%v", loginResp.Status, loginResp.Meta.Errors)
	}

	if loginResp.Data.AccessToken == "" {
		return "", fmt.Errorf("login succeeded but no access_token returned")
	}

	return loginResp.Data.AccessToken, nil
}

func extractUserID(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", fmt.Errorf("token is not a valid JWT (expected 3 parts, got %d)", len(parts))
	}
	payload := parts[1]
	switch len(payload) % 4 {
	case 2:
		payload += "=="
	case 3:
		payload += "="
	}
	decoded, err := base64.URLEncoding.DecodeString(payload)
	if err != nil {
		return "", fmt.Errorf("decoding JWT payload: %w", err)
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(decoded, &claims); err != nil {
		return "", fmt.Errorf("parsing JWT claims: %w", err)
	}
	if claims.Sub == "" {
		return "", fmt.Errorf("JWT has no 'sub' claim")
	}
	return claims.Sub, nil
}

// resolveToken returns a bearer token from either the --token flag or
// the --user/--password/--slink login flow.
func resolveToken(c *cli.Context) (string, error) {
	token := c.String("token")
	username := c.String("user")
	password := c.String("password")
	slink := c.String("slink")

	hasToken := token != ""
	hasLogin := username != "" || password != "" || slink != ""

	if !hasToken && !hasLogin {
		return "", fmt.Errorf("either --token or --user/--password/--slink is required")
	}
	if hasToken && hasLogin {
		return "", fmt.Errorf("--token and --user/--password/--slink are mutually exclusive")
	}
	if hasLogin {
		if username == "" || password == "" || slink == "" {
			return "", fmt.Errorf("--user, --password, and --slink are all required for login")
		}
		log.Printf("Logging in as %s @ %s...", username, slink)
		accessToken, err := login(username, password, slink)
		if err != nil {
			return "", fmt.Errorf("login failed: %w", err)
		}
		log.Printf("Login successful")
		return accessToken, nil
	}
	return token, nil
}

// ── Slink search ─────────────────────────────────────────────────────

type Lead struct {
	ID    int    `json:"id"`
	Name  string `json:"name"`
	Slink string `json:"slink"`
	City  string `json:"city"`
	State string `json:"state"`
}

type LeadsResponse struct {
	Data   []Lead `json:"data"`
	Status string `json:"status"`
}

func searchSlinks(query string) ([]Lead, error) {
	client := &http.Client{Timeout: 30 * time.Second}

	url := fmt.Sprintf("%s?search=%s", leadsURL, query)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("executing request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("API returned status %d: %s", resp.StatusCode, string(body))
	}

	var lr LeadsResponse
	if err := json.Unmarshal(body, &lr); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}

	return lr.Data, nil
}

// ── Channel lookup ───────────────────────────────────────────────────

type Channel struct {
	ID     int         `json:"id"`
	Name   string      `json:"name"`
	ChatID int         `json:"chat_id"`
	Meta   ChannelMeta `json:"meta"`
}

type ChannelMeta struct {
	DisplayName string `json:"displayname"`
}

type ChannelsResponse struct {
	Data []Channel `json:"data"`
	Meta Meta      `json:"meta"`
}

func findChatID(token, chatName string) (string, error) {
	userID, err := extractUserID(token)
	if err != nil {
		return "", fmt.Errorf("extracting user ID from token: %w", err)
	}

	client := &http.Client{Timeout: 30 * time.Second}
	needle := strings.ToLower(chatName)

	var matches []Channel

	for page := 1; ; page++ {
		url := fmt.Sprintf("%s/%s/channels/chats?page=%d&search=&limit=50", usersURL, userID, page)

		req, err := http.NewRequest("GET", url, nil)
		if err != nil {
			return "", fmt.Errorf("creating request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return "", fmt.Errorf("executing request: %w", err)
		}

		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("API returned status %d: %s", resp.StatusCode, string(body))
		}
		if err != nil {
			return "", fmt.Errorf("reading response: %w", err)
		}

		var cr ChannelsResponse
		if err := json.Unmarshal(body, &cr); err != nil {
			return "", fmt.Errorf("decoding response: %w", err)
		}

		for _, ch := range cr.Data {
			if strings.Contains(strings.ToLower(ch.Name), needle) ||
				strings.Contains(strings.ToLower(ch.Meta.DisplayName), needle) {
				matches = append(matches, ch)
			}
		}

		if page >= cr.Meta.LastPage {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	if len(matches) == 0 {
		return "", fmt.Errorf("no chat found matching %q", chatName)
	}
	if len(matches) > 1 {
		var names []string
		for _, m := range matches {
			display := m.Name
			if m.Meta.DisplayName != "" {
				display = m.Meta.DisplayName
			}
			names = append(names, fmt.Sprintf("%s (chat_id=%d)", display, m.ChatID))
		}
		return "", fmt.Errorf("multiple chats match %q, be more specific:\n  %s", chatName, strings.Join(names, "\n  "))
	}

	match := matches[0]
	display := match.Name
	if match.Meta.DisplayName != "" {
		display = match.Meta.DisplayName
	}
	log.Printf("Resolved chat name %q -> %q (chat_id=%d)", chatName, display, match.ChatID)
	return fmt.Sprintf("%d", match.ChatID), nil
}

// ── API types ────────────────────────────────────────────────────────

type User struct {
	ID   int      `json:"id"`
	Type string   `json:"type"`
	Meta UserMeta `json:"meta"`
}

type UserMeta struct {
	DisplayName string `json:"displayname"`
	Subtitle    string `json:"subtitle"`
	Type        string `json:"type"`
}

type FileInfo struct {
	UUID string `json:"uuid"`
	Name string `json:"name"`
	URL  string `json:"url"`
	Type string `json:"type"`
}

type Message struct {
	UUID            string    `json:"uuid"`
	CreatedAt       string    `json:"created_at"`
	Content         string    `json:"content"`
	ContentRendered string    `json:"content_rendered"`
	UserID          int       `json:"user_id"`
	User            *User     `json:"user"`
	File            *FileInfo `json:"file"`
	Type            string    `json:"type"`
	ChatID          int       `json:"chat_id"`
	DeletedAt       *string   `json:"deleted_at"`
}

type Meta struct {
	CurrentPage  int               `json:"current_page"`
	LastPage     int               `json:"last_page"`
	PerPage      int               `json:"per_page"`
	Total        int               `json:"total"`
	Participants map[string]string `json:"participants"`
}

type APIResponse struct {
	Data []Message `json:"data"`
	Meta Meta      `json:"meta"`
}

// ── Fetch ────────────────────────────────────────────────────────────

func fetchPage(client *http.Client, token string, chatID string, page int) (*APIResponse, error) {
	url := fmt.Sprintf("%s/%s/messages?page=%d", baseURL, chatID, page)

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("executing request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("API returned status %d: %s", resp.StatusCode, string(body))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}

	var apiResp APIResponse
	if err := json.Unmarshal(body, &apiResp); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}

	return &apiResp, nil
}

func fetchAllMessages(token, chatID string) ([]Message, map[string]string, error) {
	client := &http.Client{Timeout: 30 * time.Second}

	first, err := fetchPage(client, token, chatID, 1)
	if err != nil {
		return nil, nil, fmt.Errorf("fetching page 1: %w", err)
	}

	allMessages := append([]Message{}, first.Data...)
	participants := first.Meta.Participants
	lastPage := first.Meta.LastPage

	log.Printf("Total messages: %d, pages: %d", first.Meta.Total, lastPage)

	for page := 2; page <= lastPage; page++ {
		log.Printf("Fetching page %d/%d...", page, lastPage)
		resp, err := fetchPage(client, token, chatID, page)
		if err != nil {
			return nil, nil, fmt.Errorf("fetching page %d: %w", page, err)
		}
		allMessages = append(allMessages, resp.Data...)
		time.Sleep(200 * time.Millisecond)
	}

	return allMessages, participants, nil
}

// ── Rendering ────────────────────────────────────────────────────────

var htmlTagRe = regexp.MustCompile(`<[^>]*>`)

func stripHTML(s string) string {
	s = regexp.MustCompile(`(?i)<br\s*/?>`).ReplaceAllString(s, "\n")
	s = regexp.MustCompile(`(?i)<hr\s*/?>`).ReplaceAllString(s, "\n---\n")
	s = strings.ReplaceAll(s, "</p>", "\n\n")
	s = strings.ReplaceAll(s, "<\\/p>", "\n\n")
	s = htmlTagRe.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = regexp.MustCompile(`\n{3,}`).ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

func formatTime(ts string) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		t, err = time.Parse("2006-01-02T15:04:05-07:00", ts)
		if err != nil {
			return ts
		}
	}
	return t.Format("2006-01-02 15:04")
}

func renderMarkdown(messages []Message, participants map[string]string, chatID string) string {
	sort.Slice(messages, func(i, j int) bool {
		return messages[i].CreatedAt < messages[j].CreatedAt
	})

	var sb strings.Builder

	sb.WriteString(fmt.Sprintf("# Chat Export — %s\n\n", chatID))

	if len(participants) > 0 {
		sb.WriteString("## Participants\n\n")
		for _, name := range participants {
			sb.WriteString(fmt.Sprintf("- %s\n", name))
		}
		sb.WriteString("\n---\n\n")
	}

	sb.WriteString("## Messages\n\n")

	var lastDate string
	for _, msg := range messages {
		if msg.DeletedAt != nil {
			continue
		}

		date := formatTime(msg.CreatedAt)
		if len(date) >= 10 {
			day := date[:10]
			if day != lastDate {
				sb.WriteString(fmt.Sprintf("### %s\n\n", day))
				lastDate = day
			}
		}

		author := "Unknown"
		if msg.User != nil && msg.User.Meta.DisplayName != "" {
			author = msg.User.Meta.DisplayName
		}

		timestamp := formatTime(msg.CreatedAt)
		sb.WriteString(fmt.Sprintf("**%s** _%s_\n\n", author, timestamp))

		body := msg.Content
		if body == "" && msg.ContentRendered != "" {
			body = stripHTML(msg.ContentRendered)
		} else if msg.ContentRendered != "" {
			body = stripHTML(msg.ContentRendered)
		}

		if body != "" {
			sb.WriteString(body)
			sb.WriteString("\n")
		}

		if msg.File != nil {
			name := msg.File.Name
			if name == "" {
				name = "attachment"
			}
			if msg.File.URL != "" {
				sb.WriteString(fmt.Sprintf("\n📎 [%s](%s)\n", name, msg.File.URL))
			} else {
				sb.WriteString(fmt.Sprintf("\n📎 %s\n", name))
			}
		}

		sb.WriteString("\n---\n\n")
	}

	return sb.String()
}

type JSONExport struct {
	ChatID        string            `json:"chat_id"`
	ExportedAt    string            `json:"exported_at"`
	TotalMessages int               `json:"total_messages"`
	Participants  map[string]string `json:"participants"`
	Messages      []JSONMessage     `json:"messages"`
}

type JSONMessage struct {
	UUID     string    `json:"uuid"`
	Timestamp string   `json:"timestamp"`
	Author   string    `json:"author"`
	AuthorID int       `json:"author_id"`
	Content  string    `json:"content"`
	Type     string    `json:"type"`
	File     *JSONFile `json:"file,omitempty"`
}

type JSONFile struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	Type string `json:"type"`
}

func renderJSON(messages []Message, participants map[string]string, chatID string) ([]byte, error) {
	sort.Slice(messages, func(i, j int) bool {
		return messages[i].CreatedAt < messages[j].CreatedAt
	})

	var jsonMsgs []JSONMessage
	for _, msg := range messages {
		if msg.DeletedAt != nil {
			continue
		}

		author := "Unknown"
		if msg.User != nil && msg.User.Meta.DisplayName != "" {
			author = msg.User.Meta.DisplayName
		}

		content := msg.Content
		if content == "" && msg.ContentRendered != "" {
			content = stripHTML(msg.ContentRendered)
		}

		jm := JSONMessage{
			UUID:      msg.UUID,
			Timestamp: msg.CreatedAt,
			Author:    author,
			AuthorID:  msg.UserID,
			Content:   content,
			Type:      msg.Type,
		}

		if msg.File != nil {
			jm.File = &JSONFile{
				Name: msg.File.Name,
				URL:  msg.File.URL,
				Type: msg.File.Type,
			}
		}

		jsonMsgs = append(jsonMsgs, jm)
	}

	export := JSONExport{
		ChatID:        chatID,
		ExportedAt:    time.Now().UTC().Format(time.RFC3339),
		TotalMessages: len(jsonMsgs),
		Participants:  participants,
		Messages:      jsonMsgs,
	}

	return json.MarshalIndent(export, "", "  ")
}

// ── CLI ──────────────────────────────────────────────────────────────

// authFlags are shared between commands that need a token.
var authFlags = []cli.Flag{
	&cli.StringFlag{
		Name:    "token",
		Aliases: []string{"t"},
		Usage:   "Sdui API bearer token",
		EnvVars: []string{"SDUI_TOKEN"},
	},
	&cli.StringFlag{
		Name:    "user",
		Aliases: []string{"u"},
		Usage:   "Sdui username (use with --password and --slink)",
		EnvVars: []string{"SDUI_USER"},
	},
	&cli.StringFlag{
		Name:    "password",
		Aliases: []string{"p"},
		Usage:   "Sdui password",
		EnvVars: []string{"SDUI_PASSWORD"},
	},
	&cli.StringFlag{
		Name:    "slink",
		Aliases: []string{"s"},
		Usage:   "Sdui school link (slink)",
		EnvVars: []string{"SDUI_SLINK"},
	},
}

func main() {
	app := &cli.App{
		Name:  "sdui-export",
		Usage: "Export Sdui chat messages",
		Commands: []*cli.Command{
			{
				Name:      "list-slinks",
				Usage:     "Search for schools and their slinks",
				ArgsUsage: "<search-term>",
				Action:    cmdListSlinks,
			},
			{
				Name:  "export",
				Usage: "Export chat messages to markdown or JSON",
				Flags: append(authFlags,
					&cli.StringFlag{
						Name:  "chat-id",
						Usage: "Chat/channel ID to export",
					},
					&cli.StringFlag{
						Name:  "chat-name",
						Usage: "Chat name to search for (resolves to chat-id)",
					},
					&cli.StringFlag{
						Name:  "format",
						Value: "markdown",
						Usage: "Output format: markdown or json",
					},
					&cli.StringFlag{
						Name:  "output",
						Usage: "Output file (default: chat-<id>.<format>)",
					},
					&cli.StringFlag{
						Name:  "start",
						Usage: "Start time filter (e.g. 2026-01-01, 2026-01-01 09:00)",
					},
					&cli.StringFlag{
						Name:  "end",
						Usage: "End time filter (e.g. 2026-12-31, 2026-12-31 23:59)",
					},
				),
				Action: cmdExport,
			},
		},
	}

	if err := app.Run(os.Args); err != nil {
		log.Fatal(err)
	}
}

func cmdListSlinks(c *cli.Context) error {
	query := c.Args().First()
	if query == "" {
		return cli.Exit("Usage: sdui-export list-slinks <search-term>", 1)
	}

	leads, err := searchSlinks(query)
	if err != nil {
		return fmt.Errorf("searching slinks: %w", err)
	}

	if len(leads) == 0 {
		fmt.Printf("No schools found for %q\n", query)
		return nil
	}

	fmt.Printf("%-40s %-30s %s\n", "NAME", "SLINK", "CITY")
	fmt.Printf("%-40s %-30s %s\n", strings.Repeat("-", 40), strings.Repeat("-", 30), strings.Repeat("-", 20))
	for _, l := range leads {
		fmt.Printf("%-40s %-30s %s\n", l.Name, l.Slink, l.City)
	}

	return nil
}

func cmdExport(c *cli.Context) error {
	token, err := resolveToken(c)
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}

	chatID := c.String("chat-id")
	chatName := c.String("chat-name")

	if chatID == "" && chatName == "" {
		return cli.Exit("either --chat-id or --chat-name is required", 1)
	}
	if chatID != "" && chatName != "" {
		return cli.Exit("--chat-id and --chat-name are mutually exclusive", 1)
	}

	if chatName != "" {
		resolved, err := findChatID(token, chatName)
		if err != nil {
			return fmt.Errorf("resolving chat name: %w", err)
		}
		chatID = resolved
	}

	format := c.String("format")
	switch format {
	case "markdown", "md", "json":
	default:
		return cli.Exit(fmt.Sprintf("unknown format %q, expected 'markdown' or 'json'", format), 1)
	}

	var startTime, endTime *time.Time
	if s := c.String("start"); s != "" {
		t, err := parseTimestamp(s)
		if err != nil {
			return cli.Exit(fmt.Sprintf("invalid --start: %v", err), 1)
		}
		startTime = &t
	}
	if s := c.String("end"); s != "" {
		t, err := parseTimestamp(s)
		if err != nil {
			return cli.Exit(fmt.Sprintf("invalid --end: %v", err), 1)
		}
		endTime = &t
	}

	output := c.String("output")
	if output == "" {
		ext := "md"
		if format == "json" {
			ext = "json"
		}
		output = fmt.Sprintf("chat-%s.%s", chatID, ext)
	}

	messages, participants, err := fetchAllMessages(token, chatID)
	if err != nil {
		return fmt.Errorf("fetching messages: %w", err)
	}

	log.Printf("Fetched %d messages", len(messages))

	messages = filterByTime(messages, startTime, endTime)
	if startTime != nil || endTime != nil {
		log.Printf("%d messages after time filter", len(messages))
	}

	var data []byte
	switch format {
	case "json":
		data, err = renderJSON(messages, participants, chatID)
		if err != nil {
			return fmt.Errorf("rendering JSON: %w", err)
		}
		data = append(data, '\n')
	default:
		data = []byte(renderMarkdown(messages, participants, chatID))
	}

	if err := os.WriteFile(output, data, 0644); err != nil {
		return fmt.Errorf("writing output file: %w", err)
	}

	log.Printf("Exported to %s", output)
	return nil
}
