package accounts

import (
	"strings"
	"testing"
)

func TestGmailSetupStepsExplainDualOAuthClients(t *testing.T) {
	steps := GmailSetupSteps()
	if len(steps) != 8 {
		t.Fatalf("expected 8 Gmail setup steps, got %d", len(steps))
	}

	var combined strings.Builder
	for _, s := range steps {
		combined.WriteString(s.Title)
		combined.WriteByte('\n')
		combined.WriteString(s.Description)
		combined.WriteByte('\n')
		combined.WriteString(s.Note)
		combined.WriteByte('\n')
	}
	text := combined.String()

	for _, want := range []string{
		"Use this client for an AI-powered agent",
		"UNCHECKED",
		"dmail mcp",
		"dmail mcp auth setup",
		"dmail mcp auth guide",
		"Branding",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("GmailSetupSteps() missing guidance %q", want)
		}
	}
}
