package prompt

import (
	"strings"
	"sync"
	"testing"
)

func strategyComposer() *PromptComposer {
	composer := NewPromptComposer()
	composer.Add(PromptSection{Name: "base", Priority: 5, Content: "# Base\n\nYou are a helpful agent."})
	composer.Add(PromptSection{Name: SectionProjectConfig, Priority: PriorityProjectConfig, Content: "# Project configuration\n\nrules"})
	composer.Add(PromptSection{Name: SectionEnvironment, Priority: PriorityEnvironment, Content: "# Environment\n\n- OS: linux"})
	composer.Add(PromptSection{Name: SectionGitStatus, Priority: PriorityGitStatus, Content: "# Git status\n\n- Branch: main"})
	composer.Add(PromptSection{Name: SectionSkills, Priority: PrioritySkills, Content: "# Skills\n\n- demo"})
	return composer
}

func TestStrategyForModelFamilies(t *testing.T) {
	cases := []struct {
		model  string
		family string
		style  SectionStyle
	}{
		{"claude-sonnet-4-5", "anthropic", StyleXMLTags},
		{"anthropic/claude-opus-4-5", "anthropic", StyleXMLTags},
		{"gpt-5.2", "openai", StyleMarkdown},
		{"o3-mini", "openai", StyleMarkdown},
		{"gemini-3.5-flash", "gemini", StyleMarkdown},
		{"qwen3.7-max", "dashscope", StyleMarkdown},
		{"dashscope/qwen-flash", "dashscope", StyleMarkdown},
		{"deepseek-v4-pro", "deepseek", StyleMarkdown},
		{"totally-unknown-model", "generic", StyleMarkdown},
		{"", "generic", StyleMarkdown},
	}
	for _, tc := range cases {
		got := StrategyForModel(tc.model)
		if got.Family != tc.family || got.Style != tc.style {
			t.Errorf("StrategyForModel(%q) = %q/%v, want %q/%v", tc.model, got.Family, got.Style, tc.family, tc.style)
		}
		if got.Guidance == "" {
			t.Errorf("StrategyForModel(%q) has empty guidance", tc.model)
		}
	}
}

func TestComposeForVariesByModel(t *testing.T) {
	composer := strategyComposer()
	claude := composer.ComposeFor(ComposeOptions{Model: "claude-sonnet-4-5"})
	gpt := composer.ComposeFor(ComposeOptions{Model: "gpt-5.2"})

	if claude == gpt {
		t.Fatal("composition should differ between model families")
	}
	if !strings.Contains(claude, `<section name="base">`) {
		t.Errorf("anthropic composition should wrap sections in XML tags, got:\n%s", claude)
	}
	if strings.Contains(gpt, "<section name=") {
		t.Errorf("openai composition should not use XML section tags, got:\n%s", gpt)
	}
	if !strings.Contains(claude, "# Model guidance (anthropic)") {
		t.Errorf("missing anthropic guidance section")
	}
	if !strings.Contains(gpt, "# Model guidance (openai)") {
		t.Errorf("missing openai guidance section")
	}
	if !strings.Contains(gpt, "# Base\n\nYou are a helpful agent.") {
		t.Errorf("markdown composition should keep section content verbatim")
	}
}

func TestComposeForVariesByRole(t *testing.T) {
	composer := strategyComposer()
	main := composer.ComposeFor(ComposeOptions{Model: "qwen3.7-max", Role: RoleMain})
	sub := composer.ComposeFor(ComposeOptions{Model: "qwen3.7-max", Role: RoleSubagent})
	workflow := composer.ComposeFor(ComposeOptions{Model: "qwen3.7-max", Role: RoleWorkflow})

	if !strings.Contains(main, "primary agent") {
		t.Errorf("main role section missing")
	}
	if !strings.Contains(main, "# Git status") {
		t.Errorf("main role should keep git status")
	}
	if !strings.Contains(sub, "subagent") || strings.Contains(sub, "# Git status") {
		t.Errorf("subagent role should identify itself and drop git status, got:\n%s", sub)
	}
	if !strings.Contains(sub, "# Environment") {
		t.Errorf("subagent should keep environment")
	}
	if !strings.Contains(workflow, "one step of a workflow") {
		t.Errorf("workflow role section missing")
	}
	if strings.Contains(workflow, "# Git status") || strings.Contains(workflow, "# Environment") {
		t.Errorf("workflow role should drop git status and environment, got:\n%s", workflow)
	}
	if !strings.Contains(workflow, "# Project configuration") {
		t.Errorf("workflow should keep project configuration")
	}

	defaultRole := composer.ComposeFor(ComposeOptions{Model: "qwen3.7-max"})
	if defaultRole != main {
		t.Errorf("empty role should default to main")
	}
}

func TestComposeForToolErrorRecovery(t *testing.T) {
	composer := strategyComposer()
	without := composer.ComposeFor(ComposeOptions{Model: "gpt-5.2"})
	if strings.Contains(without, "Tool error recovery") {
		t.Errorf("recovery section must not appear without tool errors")
	}

	with := composer.ComposeFor(ComposeOptions{
		Model: "gpt-5.2",
		ToolErrors: []ToolError{
			{ToolName: "Bash", Error: "exit status 1", Attempt: 2},
			{ToolName: "Read", Error: "file not found"},
		},
	})
	if !strings.Contains(with, "# Tool error recovery") {
		t.Fatalf("recovery section missing, got:\n%s", with)
	}
	if !strings.Contains(with, "Bash (attempt 2): exit status 1") {
		t.Errorf("failure list should include attempt annotation")
	}
	if !strings.Contains(with, "Read: file not found") {
		t.Errorf("failure list should include unannotated failure")
	}
	if !strings.Contains(with, "never repeat an identical failing call") {
		t.Errorf("recovery guidance hint missing")
	}
	if strings.Index(with, "# Tool error recovery") > strings.Index(with, "# Model guidance") {
		t.Errorf("recovery section should precede model guidance")
	}
}

func TestComposeForDoesNotMutateComposer(t *testing.T) {
	composer := strategyComposer()
	before := composer.Compose()
	_ = composer.ComposeFor(ComposeOptions{
		Model:      "claude-sonnet-4-5",
		Role:       RoleWorkflow,
		ToolErrors: []ToolError{{ToolName: "Bash", Error: "boom"}},
	})
	after := composer.Compose()
	if before != after {
		t.Errorf("ComposeFor must not mutate the composer:\nbefore=%q\nafter=%q", before, after)
	}
	if len(composer.Sections()) != 5 {
		t.Errorf("synthetic sections must not be stored, got %d sections", len(composer.Sections()))
	}
}

func TestComposeForEmptyComposer(t *testing.T) {
	composer := NewPromptComposer()
	got := composer.ComposeFor(ComposeOptions{Model: "gemini-3.5-flash", Role: RoleSubagent})
	if !strings.Contains(got, "subagent") || !strings.Contains(got, "# Model guidance (gemini)") {
		t.Errorf("empty composer should still yield role and guidance sections, got:\n%s", got)
	}
}

func TestComposerConcurrentComposeFor(t *testing.T) {
	composer := strategyComposer()
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for iteration := 0; iteration < 50; iteration++ {
				if worker%2 == 0 {
					composer.Add(PromptSection{Name: "base", Priority: 5, Content: "# Base\n\nvariant"})
				}
				_ = composer.ComposeFor(ComposeOptions{Model: "claude-sonnet-4-5", Role: RoleSubagent})
				_ = composer.Compose()
			}
		}(worker)
	}
	wg.Wait()
}
