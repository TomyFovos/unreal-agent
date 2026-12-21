//go:build (linux || darwin) && disable_tailscale

package main

import (
	"errors"
	"io"
)

const mobileTailnetEnabled = false

var newMobileTailnet = func(_, _ string, _ io.Writer) (mobileTailnet, error) {
	return nil, errors.New(mobileNoTailnet)
}
