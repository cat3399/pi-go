package web

import "github.com/cat3399/pi-go/internal/surfacewire"

func renderDOCXPreviewBytes(data []byte, fileName string) (string, error) {
	return surfacewire.RenderDOCXPreviewBytes(data, fileName)
}
