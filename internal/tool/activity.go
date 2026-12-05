package tool

import "encoding/json"

// Activity describes what a tool did independently of its runtime name.
// A tool result may carry it in details.activity alongside its original data.
type Activity struct {
	DeferredOutput bool   `json:"deferredOutput,omitempty"`
	OutputFormat   string `json:"outputFormat,omitempty"`

	Operation   string          `json:"operation"`
	Title       string          `json:"title,omitempty"`
	Path        string          `json:"path,omitempty"`
	Destination string          `json:"destination,omitempty"`
	Command     string          `json:"command,omitempty"`
	Query       string          `json:"query,omitempty"`
	URL         string          `json:"url,omitempty"`
	StartLine   int             `json:"startLine,omitempty"`
	EndLine     int             `json:"endLine,omitempty"`
	Matches     *int            `json:"matches,omitempty"`
	ExitCode    *int            `json:"exitCode,omitempty"`
	Truncated   bool            `json:"truncated,omitempty"`
	Changes     []FileChange    `json:"changes,omitempty"`
	Input       json.RawMessage `json:"input,omitempty"`
}

type FileChange struct {
	Path  string `json:"path"`
	Patch string `json:"patch"`
}
