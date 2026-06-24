package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestRenderMarkdown(t *testing.T) {
	data, err := os.ReadFile("/tmp/sample_response.json")
	if err != nil {
		t.Skipf("No sample data: %v", err)
	}

	var resp APIResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	md := renderMarkdown(resp.Data, resp.Meta.Participants, "12165178")

	if !strings.Contains(md, "# Chat Export") {
		t.Error("Missing header")
	}
	if !strings.Contains(md, "## Messages") {
		t.Error("Missing messages section")
	}
	if !strings.Contains(md, "Henriette Salzmann") {
		t.Error("Missing participant name in messages")
	}
	if !strings.Contains(md, "Zielske") {
		t.Error("Missing second participant")
	}
	// Ensure no raw HTML tags leak through
	if strings.Contains(md, "<p>") || strings.Contains(md, "</p>") {
		t.Error("Raw HTML tags found in output")
	}

	t.Logf("Generated %d bytes of markdown, preview:\n%s", len(md), md[:min(len(md), 1000)])
}

func TestRenderJSON(t *testing.T) {
	data, err := os.ReadFile("/tmp/sample_response.json")
	if err != nil {
		t.Skipf("No sample data: %v", err)
	}

	var resp APIResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	out, err := renderJSON(resp.Data, resp.Meta.Participants, "12165178")
	if err != nil {
		t.Fatalf("renderJSON: %v", err)
	}

	// Validate it's valid JSON
	var export JSONExport
	if err := json.Unmarshal(out, &export); err != nil {
		t.Fatalf("Output is not valid JSON: %v", err)
	}

	if export.ChatID != "12165178" {
		t.Errorf("ChatID = %q, want 12165178", export.ChatID)
	}
	if export.TotalMessages == 0 {
		t.Error("TotalMessages is 0")
	}
	if len(export.Messages) == 0 {
		t.Error("No messages in output")
	}
	if export.Messages[0].Author == "" || export.Messages[0].Author == "Unknown" {
		t.Error("First message author is empty/unknown")
	}
	if export.Messages[0].Content == "" {
		t.Error("First message content is empty")
	}
	// Verify chronological order
	for i := 1; i < len(export.Messages); i++ {
		if export.Messages[i].Timestamp < export.Messages[i-1].Timestamp {
			t.Errorf("Messages not sorted: [%d] %s < [%d] %s",
				i, export.Messages[i].Timestamp, i-1, export.Messages[i-1].Timestamp)
			break
		}
	}

	t.Logf("JSON export: %d messages, %d bytes", export.TotalMessages, len(out))
}

func TestExtractUserID(t *testing.T) {
	// Real-shaped JWT from the HAR (payload: {"sub":"5599266",...})
	token := "eyJ0eXAiOiJKV1QiLCJhbGciOiJSUzI1NiJ9.eyJhdWQiOiIxMDAwNyIsImp0aSI6ImM4YjE3YjU2M2MzYWQ5NGI1NTQzNTk2OTI1Mzc2NDg4YzQyOWFiY2YxN2U3NDJlZjc1NWVjMTA0YmJiZDczMjA0YTA4NWZmNzM1OTZkNmRmIiwiaWF0IjoxNzgyMzE0MDA3LjI0ODgyNiwibmJmIjoxNzgyMzE0MDA3LjI0ODgyOSwiZXhwIjoxNzgyNDg2ODA3LjI0Mzk3NSwic3ViIjoiNTU5OTI2NiIsInNjb3BlcyI6W119.fakesig"
	got, err := extractUserID(token)
	if err != nil {
		t.Fatalf("extractUserID: %v", err)
	}
	if got != "5599266" {
		t.Errorf("got %q, want 5599266", got)
	}
}

func TestExtractUserID_Invalid(t *testing.T) {
	_, err := extractUserID("not-a-jwt")
	if err == nil {
		t.Fatal("expected error for invalid token")
	}
	_, err = extractUserID("a.b")
	if err == nil {
		t.Fatal("expected error for 2-part token")
	}
}

func TestParseTimestamp(t *testing.T) {
	tests := []struct {
		input   string
		wantErr bool
		wantStr string // expected Format(time.RFC3339)
	}{
		{"2026-06-01", false, "2026-06-01T00:00:00Z"},
		{"2026-06-01 14:30", false, "2026-06-01T14:30:00Z"},
		{"2026-06-01 14:30:00", false, "2026-06-01T14:30:00Z"},
		{"2026-06-01T14:30", false, "2026-06-01T14:30:00Z"},
		{"2026-06-01T14:30:00+02:00", false, "2026-06-01T14:30:00+02:00"},
		{"not-a-date", true, ""},
		{"", true, ""},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got, err := parseTimestamp(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %v", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.input, err)
			}
			if got.Format(time.RFC3339) != tc.wantStr {
				t.Errorf("parseTimestamp(%q) = %s, want %s", tc.input, got.Format(time.RFC3339), tc.wantStr)
			}
		})
	}
}

func TestFilterByTime(t *testing.T) {
	mkMsg := func(ts string) Message {
		return Message{CreatedAt: ts, Content: ts}
	}

	msgs := []Message{
		mkMsg("2026-05-19T10:00:00+02:00"),
		mkMsg("2026-05-20T12:00:00+02:00"),
		mkMsg("2026-06-01T08:00:00+02:00"),
		mkMsg("2026-06-15T16:00:00+02:00"),
		mkMsg("2026-06-24T09:00:00+02:00"),
	}

	// No filter — all returned
	got := filterByTime(msgs, nil, nil)
	if len(got) != 5 {
		t.Errorf("no filter: got %d, want 5", len(got))
	}

	// Start only
	start, _ := parseTimestamp("2026-06-01")
	got = filterByTime(msgs, &start, nil)
	if len(got) != 3 {
		t.Errorf("start=2026-06-01: got %d, want 3", len(got))
	}

	// End only
	end, _ := parseTimestamp("2026-05-20 12:00:00")
	got = filterByTime(msgs, nil, &end)
	if len(got) != 2 {
		t.Errorf("end=2026-05-20 12:00: got %d, want 2", len(got))
	}

	// Both
	start2, _ := parseTimestamp("2026-05-20")
	end2, _ := parseTimestamp("2026-06-15T16:00:00+02:00")
	got = filterByTime(msgs, &start2, &end2)
	if len(got) != 3 {
		t.Errorf("start=2026-05-20 end=2026-06-15T16:00: got %d, want 3", len(got))
	}

	// Window that matches nothing
	start3, _ := parseTimestamp("2027-01-01")
	got = filterByTime(msgs, &start3, nil)
	if len(got) != 0 {
		t.Errorf("future start: got %d, want 0", len(got))
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
