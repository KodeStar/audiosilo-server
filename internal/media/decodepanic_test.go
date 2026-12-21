package media

import (
	"errors"
	"image"
	"io"
	"strings"
	"testing"
)

// Two formats whose decoders panic: one on its header, one past it.
func init() {
	config := func(io.Reader) (image.Config, error) { return image.Config{Width: 400, Height: 400}, nil }
	image.RegisterFormat("panics-header", "PANICS-HEADER", func(io.Reader) (image.Image, error) { panic("decoder") },
		func(io.Reader) (image.Config, error) { panic("header") })
	image.RegisterFormat("panics-body", "PANICS-BODY", func(io.Reader) (image.Image, error) { panic("decoder") }, config)
}

// A decoder's panic is the image's error, with what it panicked with and where,
// whichever way the art is read.
func TestDecoderPanicIsAnError(t *testing.T) {
	t.Parallel()
	header := func(src []byte, _ int) ([]byte, error) { _, _, err := DecodeImageConfig(src); return nil, err }
	for name, tc := range map[string]struct {
		src, value string
		decode     func([]byte, int) ([]byte, error)
	}{
		"thumbnail":            {"PANICS-BODY", "decoder", Thumbnail},
		"thumbnail's header":   {"PANICS-HEADER", "header", Thumbnail},
		"re-encoded":           {"PANICS-BODY", "decoder", ThumbnailJPEG},
		"stored":               {"PANICS-BODY", "decoder", StoredCoverJPEG},
		"the header by itself": {"PANICS-HEADER", "header", header},
	} {
		jpg, err := tc.decode([]byte(tc.src), 160)
		var p *DecodePanicError
		if jpg != nil || !errors.As(err, &p) {
			t.Errorf("%s = %d bytes, %v; want a DecodePanicError", name, len(jpg), err)
			continue
		}
		if p.Value != tc.value || !strings.Contains(string(p.Stack), "decodepanic_test.go") {
			t.Errorf("%s panicked with %v at:\n%s\nwant %q and the decoder's frame", name, p.Value, p.Stack, tc.value)
		}
	}
}
