//go:build !linux && !darwin

package main

import (
	"context"
	"io"
)

func runMobile(context.Context, []string, io.Writer) error { return unsupportedLauncher() }
