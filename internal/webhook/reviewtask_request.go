package webhook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/unitaryai/osmia/pkg/engine"
)

// Limits on the fields of a review task request.
const (
	maxReviewRequestIDLength = 128
	maxReviewRepoURLLength   = 2048
	maxReviewRefLength       = 255
	maxReviewTitleLength     = 256
	maxReviewNameLength      = 128
	maxReviewCallbackLength  = 2048
	maxReviewLabels          = 20
	maxReviewLabelLength     = 100
	// maxReviewPromptBytes bounds the prompt. An engine may pass the prompt,
	// with its own instructions around it, to the agent as one command-line
	// argument, and Linux limits a single argument to 128 KiB; half that
	// leaves room for the rest, so an accepted task never fails to start.
	maxReviewPromptBytes = 64 << 10
)

// reviewRequestIDPattern is the character set of a request ID: it is logged
// and stored, so it is kept to a plain, printable set.
var reviewRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)

// reviewLabelPattern is the character set of a label.
var reviewLabelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/=-]*$`)

// reviewTaskBody is the JSON body of a review task request.
type reviewTaskBody struct {
	RequestID    string                  `json:"request_id"`
	RepoURL      string                  `json:"repo_url"`
	CheckoutRef  string                  `json:"checkout_ref"`
	BaseRef      string                  `json:"base_ref"`
	Title        string                  `json:"title"`
	Prompt       string                  `json:"prompt"`
	Engine       string                  `json:"engine"`
	Model        string                  `json:"model"`
	ContextRepos []reviewContextRepoBody `json:"context_repos"`
	CallbackURL  string                  `json:"callback_url"`
	Labels       []string                `json:"labels"`
}

// parseReviewTaskRequest decodes body, refusing unknown fields and trailing
// data, and checks every field that does not need the controller's
// configuration. Its errors are safe to send to the caller.
func parseReviewTaskRequest(body []byte) (ReviewTaskRequest, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var b reviewTaskBody
	if err := dec.Decode(&b); err != nil {
		return ReviewTaskRequest{}, fmt.Errorf("request body is not a valid review task: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return ReviewTaskRequest{}, fmt.Errorf("request body must hold a single JSON object")
	}
	if err := b.validate(); err != nil {
		return ReviewTaskRequest{}, err
	}
	return ReviewTaskRequest{
		RequestID:    b.RequestID,
		RepoURL:      b.RepoURL,
		CheckoutRef:  b.CheckoutRef,
		BaseRef:      b.BaseRef,
		Title:        b.Title,
		Prompt:       b.Prompt,
		Engine:       b.Engine,
		Model:        b.Model,
		ContextRepos: b.contextRepos(),
		CallbackURL:  b.CallbackURL,
		Labels:       b.Labels,
	}, nil
}

// validate checks each field in turn and returns the first problem.
func (b *reviewTaskBody) validate() error {
	checks := []func() error{
		b.validateRequestID,
		b.validateRepoURL,
		b.validateCheckoutRef,
		b.validateBaseRef,
		b.validateText,
		b.validateNames,
		b.validateContextRepos,
		b.validateCallbackURL,
		b.validateLabels,
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	return nil
}

func (b *reviewTaskBody) validateRequestID() error {
	return validateReviewRequestID(b.RequestID)
}

// validateReviewRequestID checks a request ID, as submitted with a review
// task or named by a request to cancel one.
func validateReviewRequestID(requestID string) error {
	if requestID == "" {
		return fmt.Errorf("request_id is required")
	}
	if len(requestID) > maxReviewRequestIDLength || !reviewRequestIDPattern.MatchString(requestID) {
		return fmt.Errorf("request_id must be at most %d characters of letters, digits, '.', '_', ':' and '-', starting with a letter or digit", maxReviewRequestIDLength)
	}
	return nil
}

// validateRepoURL requires a plain https URL. Credentials, a query or a
// fragment are refused: the URL is logged, stored on the run and given to
// the agent, so it must not carry a secret.
func (b *reviewTaskBody) validateRepoURL() error {
	_, err := parseRepoURL("repo_url", b.RepoURL)
	return err
}

// parseRepoURL checks that value, the field named field, is a plain https
// URL and returns it parsed.
func parseRepoURL(field, value string) (*url.URL, error) {
	if value == "" {
		return nil, fmt.Errorf("%s is required", field)
	}
	if len(value) > maxReviewRepoURLLength {
		return nil, fmt.Errorf("%s must be at most %d characters", field, maxReviewRepoURLLength)
	}
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Opaque != "" {
		return nil, fmt.Errorf("%s must be an https URL", field)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(value, " \t\r\n") {
		return nil, fmt.Errorf("%s must not contain credentials, a query, a fragment or whitespace", field)
	}
	return u, nil
}

func (b *reviewTaskBody) validateCheckoutRef() error {
	if b.CheckoutRef == "" {
		return fmt.Errorf("checkout_ref is required")
	}
	if len(b.CheckoutRef) > maxReviewRefLength {
		return fmt.Errorf("checkout_ref must be at most %d characters", maxReviewRefLength)
	}
	return nil
}

// validateBaseRef accepts only a full, lower-case SHA-1 commit ID, never a
// branch or other ref name, so the value can never reach git as an option
// or a refspec.
func (b *reviewTaskBody) validateBaseRef() error {
	if b.BaseRef != "" && !engine.IsFullSHA1(b.BaseRef) {
		return fmt.Errorf("base_ref must be a full 40-character lower-case commit ID")
	}
	return nil
}

func (b *reviewTaskBody) validateText() error {
	if strings.TrimSpace(b.Prompt) == "" {
		return fmt.Errorf("prompt is required")
	}
	if !utf8.ValidString(b.Prompt) {
		return fmt.Errorf("prompt must be valid UTF-8")
	}
	if len(b.Prompt) > maxReviewPromptBytes {
		return fmt.Errorf("prompt must be at most %d bytes", maxReviewPromptBytes)
	}
	if utf8.RuneCountInString(b.Title) > maxReviewTitleLength {
		return fmt.Errorf("title must be at most %d characters", maxReviewTitleLength)
	}
	if strings.ContainsFunc(b.Title, unicode.IsControl) {
		return fmt.Errorf("title must not contain control characters")
	}
	return nil
}

func (b *reviewTaskBody) validateNames() error {
	names := []struct{ field, value string }{
		{"engine", b.Engine},
		{"model", b.Model},
	}
	for _, n := range names {
		if len(n.value) > maxReviewNameLength || strings.ContainsFunc(n.value, unicode.IsSpace) || strings.ContainsFunc(n.value, unicode.IsControl) {
			return fmt.Errorf("%s must be at most %d characters, without whitespace", n.field, maxReviewNameLength)
		}
	}
	return nil
}

// validateCallbackURL only checks presence and length; the controller
// checks the URL against the callbacks policy. Its value is never quoted in
// an error, since it can carry a token.
func (b *reviewTaskBody) validateCallbackURL() error {
	if b.CallbackURL == "" {
		return fmt.Errorf("callback_url is required")
	}
	if len(b.CallbackURL) > maxReviewCallbackLength {
		return fmt.Errorf("callback_url must be at most %d characters", maxReviewCallbackLength)
	}
	return nil
}

func (b *reviewTaskBody) validateLabels() error {
	if len(b.Labels) > maxReviewLabels {
		return fmt.Errorf("labels must hold at most %d entries", maxReviewLabels)
	}
	for i, label := range b.Labels {
		if len(label) > maxReviewLabelLength || !reviewLabelPattern.MatchString(label) {
			return fmt.Errorf("labels[%d] must be at most %d characters of letters, digits, '.', '_', ':', '/', '=' and '-', starting with a letter or digit", i, maxReviewLabelLength)
		}
	}
	return nil
}
