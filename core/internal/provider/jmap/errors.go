package jmap

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	gojmap "git.sr.ht/~rockorager/go-jmap"

	"github.com/arqueon/dux-mail/core/errdefs"
)

// httpError represents an HTTP-level error returned by a JMAP endpoint,
// including optional RFC 7807 / RFC 8620 problem+json fields and Retry-After.
type httpError struct {
	Status int
	Type   string
	Detail string
	Until  time.Time
}

func (e *httpError) RetryAfter() time.Duration { return max(0, time.Until(e.Until)) }

func (e *httpError) Error() string {
	switch {
	case e.Type != "" && e.Detail != "":
		return fmt.Sprintf("jmap: HTTP %d %s: %s", e.Status, e.Type, e.Detail)
	case e.Detail != "":
		return fmt.Sprintf("jmap: HTTP %d: %s", e.Status, e.Detail)
	case e.Type != "":
		return fmt.Sprintf("jmap: HTTP %d %s", e.Status, e.Type)
	default:
		return fmt.Sprintf("jmap: HTTP %d", e.Status)
	}
}

func parseRetryAfter(val string) time.Time {
	val = strings.TrimSpace(val)
	if val == "" {
		return time.Time{}
	}
	if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
		return time.Now().Add(time.Duration(secs) * time.Second)
	}
	if ts, err := http.ParseTime(val); err == nil {
		return ts
	}
	return time.Time{}
}

// methodErr wraps a JMAP method-level error invocation (RFC 8620 Section 3.6.2).
type methodErr struct {
	Method string
	Err    *gojmap.MethodError
}

func (e *methodErr) Error() string {
	return fmt.Sprintf("jmap %s: %s", e.Method, e.Err.Error())
}

// setErr wraps a JMAP */set or Email/import SetError (RFC 8620 Section 5.3).
type setErr struct {
	Method string
	ID     string
	Err    *gojmap.SetError
}

func (e *setErr) Error() string {
	if e.Err.Description != nil && *e.Err.Description != "" {
		return fmt.Sprintf("jmap %s (%s): %s: %s", e.Method, e.ID, e.Err.Type, *e.Err.Description)
	}
	return fmt.Sprintf("jmap %s (%s): %s", e.Method, e.ID, e.Err.Type)
}

func isCannotCalculateChanges(err error) bool {
	var me *methodErr
	if errors.As(err, &me) && me.Err != nil {
		return me.Err.Type == "cannotCalculateChanges"
	}
	return false
}

// classify maps JMAP HTTP, method, and transport failures onto errdefs kinds
// so the pending-op queue and sync engine apply the right retry/auth policy.
func classify(err error) error {
	if err == nil {
		return nil
	}
	var kerr *errdefs.Error
	if errors.As(err, &kerr) {
		return err
	}
	var he *httpError
	if errors.As(err, &he) {
		switch {
		case he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden:
			return errdefs.Wrap(errdefs.KindAuth, err)
		case he.Status == http.StatusTooManyRequests:
			return errdefs.Wrap(errdefs.KindRateLimit, err)
		case strings.HasSuffix(he.Type, ":limit") || strings.Contains(strings.ToLower(he.Type), "ratelimit"):
			return errdefs.Wrap(errdefs.KindRateLimit, err)
		case he.Status >= 500:
			return errdefs.Wrap(errdefs.KindNetwork, err)
		default:
			return errdefs.Wrap(errdefs.KindPermanent, err)
		}
	}
	var me *methodErr
	if errors.As(err, &me) && me.Err != nil {
		switch me.Err.Type {
		case "serverUnavailable", "serverFail", "serverPartialFail":
			return errdefs.Wrap(errdefs.KindNetwork, err)
		case "rateLimit", "tooManyChanges":
			return errdefs.Wrap(errdefs.KindRateLimit, err)
		case "accountReadOnly", "forbidden":
			return errdefs.Wrap(errdefs.KindAuth, err)
		default:
			return errdefs.Wrap(errdefs.KindPermanent, err)
		}
	}
	var se *setErr
	if errors.As(err, &se) && se.Err != nil {
		switch se.Err.Type {
		case "rateLimit":
			return errdefs.Wrap(errdefs.KindRateLimit, err)
		case "forbidden":
			return errdefs.Wrap(errdefs.KindAuth, err)
		default:
			return errdefs.Wrap(errdefs.KindPermanent, err)
		}
	}
	return errdefs.Wrap(errdefs.KindNetwork, err)
}
