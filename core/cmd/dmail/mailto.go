package main

import (
	"context"
	"fmt"
	"net/url"
	"os/exec"
	"strings"
)

const desktopEntryID = "org.arqueon.duxmail.desktop"

type defaultMailStatus struct {
	DesktopID string `json:"desktopId"`
	IsDefault bool   `json:"isDefault"`
}

var execXdgMime = func(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "xdg-mime", args...).CombinedOutput()
}

func queryDefaultMail(ctx context.Context) (defaultMailStatus, error) {
	out, err := execXdgMime(ctx, "query", "default", "x-scheme-handler/mailto")
	if err != nil {
		return defaultMailStatus{}, fmt.Errorf("xdg-mime query: %w: %s", err, strings.TrimSpace(string(out)))
	}
	current := strings.TrimSpace(string(out))
	return defaultMailStatus{
		DesktopID: current,
		IsDefault: strings.EqualFold(current, desktopEntryID),
	}, nil
}

func setDefaultMail(ctx context.Context) (defaultMailStatus, error) {
	out, err := execXdgMime(ctx, "default", desktopEntryID, "x-scheme-handler/mailto")
	if err != nil {
		return defaultMailStatus{}, fmt.Errorf("xdg-mime default: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return queryDefaultMail(ctx)
}

type mailtoIntent struct {
	To      []string
	Cc      []string
	Bcc     []string
	Subject string
	Body    string
}

func isMailtoURI(raw string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "mailto:")
}

func stripHeaderBreaks(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	return strings.TrimSpace(s)
}

func splitAddressList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';'
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if cleaned := stripHeaderBreaks(p); cleaned != "" {
			out = append(out, cleaned)
		}
	}
	return out
}

func appendUniqueAddresses(dst []string, seen map[string]bool, items ...string) []string {
	for _, item := range items {
		for _, addr := range splitAddressList(item) {
			key := strings.ToLower(addr)
			if seen[key] {
				continue
			}
			seen[key] = true
			dst = append(dst, addr)
		}
	}
	return dst
}

// parseMailtoURI parses an RFC 6068 mailto URI without turning literal '+'
// characters in subaddressed email addresses (user+tag@example.com) into
// spaces, while still decoding '+' as space in query fields like subject/body.
func parseMailtoURI(raw string) (mailtoIntent, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return mailtoIntent{}, fmt.Errorf("empty mailto URI")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return mailtoIntent{}, fmt.Errorf("invalid mailto URI: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "mailto") {
		return mailtoIntent{}, fmt.Errorf("unsupported URI scheme %q (expected mailto)", u.Scheme)
	}

	var out mailtoIntent
	seenTo := map[string]bool{}
	seenCc := map[string]bool{}
	seenBcc := map[string]bool{}

	rawDest := u.Opaque
	if rawDest == "" {
		rawDest = u.Path
	}
	if rawDest != "" {
		if unescaped, err := url.PathUnescape(rawDest); err == nil {
			rawDest = unescaped
		}
		out.To = appendUniqueAddresses(out.To, seenTo, rawDest)
	}

	if u.RawQuery != "" {
		for _, pair := range strings.Split(u.RawQuery, "&") {
			if pair == "" {
				continue
			}
			kRaw, vRaw, _ := strings.Cut(pair, "=")
			k, err := url.QueryUnescape(kRaw)
			if err != nil {
				k = kRaw
			}
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "to":
				v, err := url.PathUnescape(vRaw)
				if err != nil {
					v = vRaw
				}
				out.To = appendUniqueAddresses(out.To, seenTo, v)
			case "cc":
				v, err := url.PathUnescape(vRaw)
				if err != nil {
					v = vRaw
				}
				out.Cc = appendUniqueAddresses(out.Cc, seenCc, v)
			case "bcc":
				v, err := url.PathUnescape(vRaw)
				if err != nil {
					v = vRaw
				}
				out.Bcc = appendUniqueAddresses(out.Bcc, seenBcc, v)
			case "subject":
				v, err := url.QueryUnescape(vRaw)
				if err != nil {
					v = vRaw
				}
				out.Subject = stripHeaderBreaks(v)
			case "body":
				v, err := url.QueryUnescape(vRaw)
				if err != nil {
					v = vRaw
				}
				out.Body = strings.ReplaceAll(v, "\r\n", "\n")
			}
		}
	}

	return out, nil
}

func (m mailtoIntent) composePayload() map[string]any {
	payload := map[string]any{}
	if len(m.To) > 0 {
		payload["to"] = m.To
	}
	if len(m.Cc) > 0 {
		payload["cc"] = m.Cc
	}
	if len(m.Bcc) > 0 {
		payload["bcc"] = m.Bcc
	}
	if m.Subject != "" {
		payload["subject"] = m.Subject
	}
	if m.Body != "" {
		payload["body"] = m.Body
	}
	if len(payload) == 0 {
		return nil
	}
	return payload
}

func extractStringSliceParam(v any) []string {
	switch x := v.(type) {
	case string:
		return splitAddressList(x)
	case []string:
		var out []string
		for _, item := range x {
			out = append(out, splitAddressList(item)...)
		}
		return out
	case []any:
		var out []string
		for _, item := range x {
			if s, ok := item.(string); ok {
				out = append(out, splitAddressList(s)...)
			}
		}
		return out
	default:
		return nil
	}
}

func extractComposePayload(p map[string]any) (map[string]any, error) {
	if len(p) == 0 {
		return nil, nil
	}
	var intent mailtoIntent
	if rawMailto, _ := p["mailto"].(string); strings.TrimSpace(rawMailto) != "" {
		parsed, err := parseMailtoURI(rawMailto)
		if err != nil {
			return nil, err
		}
		intent = parsed
	}

	seenTo := map[string]bool{}
	for _, a := range intent.To {
		seenTo[strings.ToLower(a)] = true
	}
	seenCc := map[string]bool{}
	for _, a := range intent.Cc {
		seenCc[strings.ToLower(a)] = true
	}
	seenBcc := map[string]bool{}
	for _, a := range intent.Bcc {
		seenBcc[strings.ToLower(a)] = true
	}

	if extraTo := extractStringSliceParam(p["to"]); len(extraTo) > 0 {
		intent.To = appendUniqueAddresses(intent.To, seenTo, extraTo...)
	}
	if extraCc := extractStringSliceParam(p["cc"]); len(extraCc) > 0 {
		intent.Cc = appendUniqueAddresses(intent.Cc, seenCc, extraCc...)
	}
	if extraBcc := extractStringSliceParam(p["bcc"]); len(extraBcc) > 0 {
		intent.Bcc = appendUniqueAddresses(intent.Bcc, seenBcc, extraBcc...)
	}
	if subj, _ := p["subject"].(string); subj != "" {
		intent.Subject = stripHeaderBreaks(subj)
	}
	if body, _ := p["body"].(string); body != "" {
		intent.Body = strings.ReplaceAll(body, "\r\n", "\n")
	}

	return intent.composePayload(), nil
}
