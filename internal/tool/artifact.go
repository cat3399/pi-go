package tool

import (
	"errors"
	"fmt"
	"io"

	"github.com/cat3399/pi-go/internal/artifact"
)

var (
	ErrArtifactSecurity = artifact.ErrArtifactSecurity
	ErrArtifactIO       = artifact.ErrArtifactIO
)

type artifactFile = io.WriteCloser
type artifactFactory = artifact.Factory

func newArtifactStore(root string) (*artifact.Store, error) {
	return artifact.NewStore(root, "pi-bash-")
}

func ReadCoreArtifact(root, ref string, offset, limit int) (artifact.Page, error) {
	page, err := artifact.ReadPage(root, ref, offset, limit)
	if errors.Is(err, artifact.ErrOffset) {
		return page, fmt.Errorf("%w: %w", ErrFilesystemPath, err)
	}
	return page, err
}
