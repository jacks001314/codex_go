//go:build !cgo

package recap

import "errors"

type playbackDevice struct{}

func OpenAudio(_ [][2]float32, _ bool) (Audio, error) {
	return nil, errors.New("recap audio requires cgo")
}
