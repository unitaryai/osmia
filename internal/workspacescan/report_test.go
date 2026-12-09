package workspacescan

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseReadsEntriesAndCounts(t *testing.T) {
	message := `{"kind":"withheld","path":"/workspace/repo/.env","rule":"osmia-secret-file"}
{"kind":"flagged","path":"/context/git.example.com/acme/lib/README.md","line":2,"rule":"osmia-injection-override"}
{"kind":"summary","withheld":3,"flagged":1}
`

	report, err := Parse(message)

	require.NoError(t, err)
	assert.Equal(t, []WithheldFile{{Path: "/workspace/repo/.env", Rule: "osmia-secret-file"}}, report.WithheldFiles)
	assert.Equal(t, []FlaggedLine{{Path: "/context/git.example.com/acme/lib/README.md", Line: 2, Rule: "osmia-injection-override"}}, report.FlaggedLines)
	assert.Equal(t, 3, report.WithheldCount, "the count covers entries that did not fit in the message")
	assert.Equal(t, 1, report.FlaggedCount)
}

func TestParseCleanReportHasEmptyLists(t *testing.T) {
	report, err := Parse(`{"kind":"summary","withheld":0,"flagged":0}` + "\n")

	require.NoError(t, err)
	assert.NotNil(t, report.WithheldFiles, "an empty list is sent as [] rather than null")
	assert.NotNil(t, report.FlaggedLines)
	assert.True(t, report.Complete())
	assert.False(t, report.ApprovalBlocked())
}

func TestParseRefusesReportsTheScanDidNotFinishWriting(t *testing.T) {
	tests := []struct {
		name    string
		message string
		wantErr string
	}{
		{name: "empty", message: "", wantErr: "no summary line"},
		{name: "cut before the summary", message: `{"kind":"withheld","path":"/workspace/repo/.env","rule":"r"}`, wantErr: "no summary line"},
		{name: "line after the summary", message: `{"kind":"summary","withheld":0,"flagged":0}` + "\n" + `{"kind":"withheld","path":"/a","rule":"r"}`, wantErr: "follows the summary"},
		{name: "not JSON", message: "gitleaks: fatal error", wantErr: "not valid JSON"},
		{name: "unknown kind", message: `{"kind":"secret","path":"/a","rule":"r"}`, wantErr: "unknown kind"},
		{name: "entry without a path", message: `{"kind":"withheld","rule":"r"}`, wantErr: "without a path or rule"},
		{name: "summary without counts", message: `{"kind":"summary"}`, wantErr: "without valid counts"},
		{name: "negative count", message: `{"kind":"summary","withheld":-1,"flagged":0}`, wantErr: "without valid counts"},
		{
			name:    "summary counts fewer than listed",
			message: `{"kind":"withheld","path":"/a","rule":"r"}` + "\n" + `{"kind":"summary","withheld":0,"flagged":0}`,
			wantErr: "counts fewer entries",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse(tt.message)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestReportVerdicts(t *testing.T) {
	tests := []struct {
		name            string
		report          Report
		wantComplete    bool
		wantApprovalBlk bool
	}{
		{name: "clean", report: Report{}, wantComplete: true, wantApprovalBlk: false},
		{name: "file withheld", report: Report{WithheldCount: 1}, wantComplete: false, wantApprovalBlk: true},
		{name: "line flagged", report: Report{FlaggedCount: 1}, wantComplete: true, wantApprovalBlk: true},
		{name: "unavailable", report: *Unavailable("the scan did not finish"), wantComplete: false, wantApprovalBlk: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantComplete, tt.report.Complete())
			assert.Equal(t, tt.wantApprovalBlk, tt.report.ApprovalBlocked())
		})
	}
}
