//go:build !linux

package main

import (
	"fmt"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/sandbox"
)

func applyAndExec(_ *sandbox.LandlockConfig) error {
	return fmt.Errorf("landlock confinement requires Linux")
}
