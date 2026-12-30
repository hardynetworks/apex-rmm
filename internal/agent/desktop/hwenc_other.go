//go:build !windows && !(linux && (amd64 || arm64) && !nodlopen)

package desktop

import "errors"

var errNoHWEnc = errors.New("no hardware encoder support on this platform yet")

func probeHWEncoder() (string, error) { return "", errNoHWEnc }

func newHWEncoder(w, h, bitrate int, fps float64) (VideoEncoder, error) { return nil, errNoHWEnc }
