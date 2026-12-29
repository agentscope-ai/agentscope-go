package tool

import (
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/platform"
)

func TestWindowsReadOnlyRejectsCommandsWithSideEffects(t *testing.T) {
	tests := []struct {
		shell platform.ShellType
		cmd   string
	}{
		{platform.ShellCmd, "dir & del file.txt"},
		{platform.ShellCmd, "dir > output.txt"},
		{platform.ShellCmd, "sort /o output.txt input.txt"},
		{platform.ShellCmd, "sort --output=output.txt input.txt"},
		{platform.ShellCmd, "find . -delete"},
		{platform.ShellCmd, "hostname example"},
		{platform.ShellCmd, "tree --output=output.txt"},
		{platform.ShellCmd, "set NAME=value"},
		{platform.ShellCmd, "dir %COMMAND%"},
		{platform.ShellCmd, "ls -la"},
		{platform.ShellPowerShell, "Get-Content x; Remove-Item y"},
		{platform.ShellPowerShell, "Get-Content x > output.txt"},
		{platform.ShellPowerShell, "Write-Output $(Set-Content out.txt x)"},
		{platform.ShellPowerShell, "Get-ChildItem | Where-Object { Set-Content out.txt x }"},
		{platform.ShellPowerShell, "Write-Output.exe anything"},
		{platform.ShellPowerShell, "Get-Help -Online"},
		{platform.ShellPowerShell, "Get-Command Invoke-Something"},
		{platform.ShellPowerShell, "gcm Invoke-Something"},
	}
	for _, tt := range tests {
		t.Run(tt.cmd, func(t *testing.T) {
			if checkWindowsReadOnly(tt.cmd, tt.shell) {
				t.Errorf("classified as read-only: %q", tt.cmd)
			}
		})
	}
}

func TestWindowsReadOnlyStillAllowsSimpleReadCommands(t *testing.T) {
	tests := []struct {
		shell platform.ShellType
		cmd   string
	}{
		{platform.ShellCmd, "dir C:\\work"},
		{platform.ShellCmd, "type input.txt"},
		{platform.ShellCmd, "echo hi"},
		{platform.ShellPowerShell, "echo hi"},
		{platform.ShellPowerShell, "get-content file.txt | select-string needle"},
		{platform.ShellPowerShell, "Get-Location; Get-Date"},
	}
	for _, tt := range tests {
		t.Run(tt.cmd, func(t *testing.T) {
			if !checkWindowsReadOnly(tt.cmd, tt.shell) {
				t.Errorf("did not classify as read-only: %q", tt.cmd)
			}
		})
	}
}
