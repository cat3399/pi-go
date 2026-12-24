package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/cat3399/pi-go/internal/env"
)

// PrepareImport resolves the workspace once, from the same header that will
// be copied. Only an explicit override rewrites the header. Unknown fields,
// diagnostics before the header and all entry bytes survive the import.
func PrepareImport(input io.Reader, override string) (env.Target, io.Reader, error) {
	r := bufio.NewReader(input)
	var prefix bytes.Buffer
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 && json.Valid(line) {
			header, err := decodeDiscoverableHeader(line)
			if err != nil {
				return env.Target{}, nil, fmt.Errorf("%w: import header: %w", ErrInvalidSession, err)
			}
			target := env.Target{EnvironmentID: header.EnvironmentID(), CWD: header.WorkingDir()}
			target.PathStyle = inferSessionPathStyle(target.EnvironmentID, target.CWD)
			if override = strings.TrimSpace(override); override != "" {
				target.CWD, err = resolveWorkingDirForEnv(target.EnvironmentID, target.PathStyle, override)
				if err != nil {
					return env.Target{}, nil, err
				}
				fields, err := decodeObject(line)
				if err != nil {
					return env.Target{}, nil, err
				}
				fields["cwd"], err = json.Marshal(target.CWD)
				if err != nil {
					return env.Target{}, nil, err
				}
				if err := json.NewEncoder(&prefix).Encode(fields); err != nil {
					return env.Target{}, nil, err
				}
			} else {
				prefix.Write(line)
			}
			return target, io.MultiReader(&prefix, r), nil
		}
		if err != nil {
			return env.Target{}, nil, fmt.Errorf("%w: missing import header: %w", ErrInvalidSession, err)
		}
		prefix.Write(line)
	}
}
