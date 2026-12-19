package media

import (
	"bytes"
	"fmt"
	"image"
	"runtime/debug"
)

// DecodePanicError is an image whose decoding panicked: a decoder's bug met by
// that image's bytes, which are often a stranger's. It is the image's failure,
// like any other it can't be decoded for, and never the server's: most
// thumbnails are made on goroutines net/http doesn't recover.
type DecodePanicError struct {
	Value any    // what it panicked with
	Stack []byte // where
}

func (e *DecodePanicError) Error() string {
	return fmt.Sprintf("decoding the image panicked: %v", e.Value)
}

// recoverDecode, deferred, makes a panic the function's error.
func recoverDecode(err *error) {
	if p := recover(); p != nil {
		*err = &DecodePanicError{Value: p, Stack: debug.Stack()}
	}
}

// DecodeImageConfig is image.DecodeConfig of src, a decoder's panic a
// *DecodePanicError.
func DecodeImageConfig(src []byte) (cfg image.Config, format string, err error) {
	defer recoverDecode(&err)
	return image.DecodeConfig(bytes.NewReader(src))
}
