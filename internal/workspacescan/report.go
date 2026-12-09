package workspacescan

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Kind is the kind of a line of the scan's report.
type Kind string

// The kinds of report line.
const (
	// KindWithheld is a file the secret scan matched and deleted.
	KindWithheld Kind = "withheld"
	// KindFlagged is a line the injection scan matched.
	KindFlagged Kind = "flagged"
	// KindSummary ends the report with the full counts.
	KindSummary Kind = "summary"
)

// Report is what the workspace scan found. Its lists hold as many entries
// as fitted in the scan's termination message; the counts are always
// complete.
type Report struct {
	// WithheldFiles are files removed from the agent's reach because they
	// hold, or are named like they hold, a secret.
	WithheldFiles []WithheldFile `json:"withheld_files"`
	// FlaggedLines are lines that look like text aimed at the reviewer.
	FlaggedLines []FlaggedLine `json:"flagged_lines"`
	// WithheldCount is how many files were withheld, listed or not.
	WithheldCount int `json:"withheld_count"`
	// FlaggedCount is how many lines were flagged, listed or not.
	FlaggedCount int `json:"flagged_count"`
	// Error, when set, says why the scan's report could not be read. Such
	// a report says nothing about the workspace, so it is incomplete.
	Error string `json:"error,omitempty"`
}

// WithheldFile is a file the scan removed. It names the file and the rule
// that matched, never what matched.
type WithheldFile struct {
	Path string `json:"path"`
	Rule string `json:"rule"`
}

// FlaggedLine is a line the scan flagged as aimed at the reviewer.
type FlaggedLine struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Rule string `json:"rule"`
}

// Unavailable returns the report of a scan whose result could not be read,
// for the given reason.
func Unavailable(reason string) *Report {
	return &Report{WithheldFiles: []WithheldFile{}, FlaggedLines: []FlaggedLine{}, Error: reason}
}

// Complete reports whether the agent saw everything it was asked to
// review: the report was read and no file was withheld.
func (r *Report) Complete() bool {
	return r.Error == "" && r.WithheldCount == 0
}

// ApprovalBlocked reports whether the review must not be approved by an
// AI: it is incomplete, or text aimed at the reviewer was found.
func (r *Report) ApprovalBlocked() bool {
	return !r.Complete() || r.FlaggedCount > 0
}

// reportLine is one JSON line of the termination message.
type reportLine struct {
	Kind     Kind   `json:"kind"`
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Rule     string `json:"rule"`
	Withheld *int   `json:"withheld"`
	Flagged  *int   `json:"flagged"`
}

// errNoSummary is returned for a report the scan did not finish writing.
var errNoSummary = errors.New("scan report has no summary line")

// Parse reads the scan container's termination message. It refuses a
// message whose last line is not the summary, or with a line it does not
// understand, since either means the scan did not finish as written.
func Parse(message string) (*Report, error) {
	report := &Report{WithheldFiles: []WithheldFile{}, FlaggedLines: []FlaggedLine{}}
	var summary *reportLine
	scanner := bufio.NewScanner(strings.NewReader(message))
	for n := 1; scanner.Scan(); n++ {
		if summary != nil {
			return nil, fmt.Errorf("scan report line %d follows the summary", n)
		}
		line, err := parseLine(scanner.Bytes())
		if err != nil {
			return nil, fmt.Errorf("scan report line %d: %w", n, err)
		}
		switch line.Kind {
		case KindWithheld:
			report.WithheldFiles = append(report.WithheldFiles, WithheldFile{Path: line.Path, Rule: line.Rule})
		case KindFlagged:
			report.FlaggedLines = append(report.FlaggedLines, FlaggedLine{Path: line.Path, Line: line.Line, Rule: line.Rule})
		case KindSummary:
			summary = &line
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("reading scan report: %w", err)
	}
	if summary == nil {
		return nil, errNoSummary
	}
	report.WithheldCount, report.FlaggedCount = *summary.Withheld, *summary.Flagged
	if report.WithheldCount < len(report.WithheldFiles) || report.FlaggedCount < len(report.FlaggedLines) {
		return nil, fmt.Errorf("scan report summary counts fewer entries than it lists")
	}
	return report, nil
}

// parseLine decodes one line and checks it has the fields its kind needs.
func parseLine(raw []byte) (reportLine, error) {
	var line reportLine
	if err := json.Unmarshal(raw, &line); err != nil {
		return reportLine{}, fmt.Errorf("not valid JSON: %w", err)
	}
	switch line.Kind {
	case KindWithheld, KindFlagged:
		if line.Path == "" || line.Rule == "" {
			return reportLine{}, fmt.Errorf("%s entry without a path or rule", line.Kind)
		}
	case KindSummary:
		if line.Withheld == nil || line.Flagged == nil || *line.Withheld < 0 || *line.Flagged < 0 {
			return reportLine{}, fmt.Errorf("summary without valid counts")
		}
	default:
		return reportLine{}, fmt.Errorf("unknown kind %q", line.Kind)
	}
	return line, nil
}
