package main

import (
	"bytes"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestSkillInstallsReferences(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "koryphos")
	if err := installSkill(dir); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{
		"SKILL.md",
		"references/economical-execution.md",
		"references/engentic.md",
		"references/handoff.md",
		"references/implementation-brief.md",
		"references/review-brief.md",
		"references/runbook.md",
	} {
		want := readSkillMarkdown(t, file)
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(file)))
		if err != nil {
			t.Error(err)
		} else if string(got) != want {
			t.Errorf("installed %s differs from the embedded file", file)
		}
	}
}

func TestSkillStaysCompact(t *testing.T) {
	body := readSkillMarkdown(t, "SKILL.md")
	lines := strings.Count(strings.TrimSuffix(body, "\n"), "\n") + 1
	if lines > 55 || len(body) > 4096 {
		t.Errorf("SKILL.md is %d lines and %d bytes, want at most 55 lines and 4096 bytes", lines, len(body))
	}
}

func TestSkillRelativeLinks(t *testing.T) {
	references, err := fs.Glob(assets, "skill/references/*.md")
	if err != nil || len(references) == 0 {
		t.Fatalf("find embedded references: %v", err)
	}
	// Match inline links and reference definitions in the embedded Markdown.
	destinations := regexp.MustCompile("(?m)(?:\\[[^\\]\\n]*\\]\\(\\s*|^ {0,3}\\[[^\\]\\n]+\\]:[ \\t]*)(?:<([^>\\n]+)>|([^\\s)]+))")
	for _, file := range append([]string{"skill/SKILL.md"}, references...) {
		body := readSkillMarkdown(t, strings.TrimPrefix(file, "skill/"))
		for _, match := range destinations.FindAllStringSubmatch(body, -1) {
			destination := match[1] + match[2]
			link, err := url.Parse(destination)
			if err != nil {
				t.Errorf("%s: invalid link %q: %v", file, destination, err)
				continue
			}
			if link.IsAbs() || link.Host != "" {
				continue
			}
			target := file
			if link.Path != "" {
				target = path.Join(path.Dir(file), link.Path)
			}
			data, err := fs.ReadFile(assets, target)
			if err != nil {
				t.Errorf("%s: link %q does not resolve: %v", file, destination, err)
				continue
			}
			if link.Fragment != "" && !skillHeadingAnchors(data)[link.Fragment] {
				t.Errorf("%s: link %q has no matching heading in %s", file, destination, target)
			}
		}
	}
}

func skillHeadingAnchors(data []byte) map[string]bool {
	// Embedded references use ATX headings and GitHub-style heading links.
	heading := regexp.MustCompile("(?m)^ {0,3}#{1,6}[ \\t]+(.+)$")
	punctuation := regexp.MustCompile(`[^\pL\pM\pN_ -]`)
	anchors := make(map[string]bool)
	counts := make(map[string]int)
	for _, match := range heading.FindAllSubmatch(data, -1) {
		title := strings.TrimSpace(string(bytes.TrimRight(match[1], "#")))
		slug := strings.ReplaceAll(punctuation.ReplaceAllString(strings.ToLower(title), ""), " ", "-")
		anchor := slug
		for anchors[anchor] {
			counts[slug]++
			anchor = slug + "-" + strconv.Itoa(counts[slug])
		}
		anchors[anchor] = true
	}
	return anchors
}

func TestSkillEconomicalExecutionScenarios(t *testing.T) {
	const guide = "references/economical-execution.md"
	scenarios := []struct {
		name     string
		concepts map[string][]string
	}{
		{
			name: "limited model needs high effort for a focused unit test",
			concepts: map[string][]string{
				guide: {`model.{0,30}effort.{0,30}together`, `high effort.{0,60}unit test`},
			},
		},
		{
			name: "capable engineer can reduce effort after ambiguity is resolved",
			concepts: map[string][]string{
				guide: {`de-escalat\w*.{0,75}resolv\w*.{0,20}ambiguity`, `bounded.{0,30}cheaper profile`, `short (patch|diff).{0,40}insufficient`},
			},
		},
		{
			name: "consequential concurrency change needs strong reasoning",
			concepts: map[string][]string{
				guide: {`escalat\w+.{0,140}architectural uncertainty`, `strong reasoning.{0,30}concurrency`, `interleavings.{0,45}consequential`},
			},
		},
		{
			name: "localized fix follows an accepted plan",
			concepts: map[string][]string{
				guide: {`accepted plan`, `target regression verification`, `direct correction`, `worker send -next`, `-resume-from`, `fresh implementation worker`},
			},
		},
		{
			name: "multiple findings have one root cause",
			concepts: map[string][]string{
				guide:                                {`classify findings`, `shared root causes.{0,35}(one|single) remediation`, `reopen.{0,45}only on new evidence or changed assumptions`},
				"references/implementation-brief.md": {`consolidated finding`, `earlier decisions and rejected findings`},
			},
		},
		{
			name: "repository requires a full check",
			concepts: map[string][]string{
				guide:                    {`repository rules first`, `mandatory comprehensive gate.{0,30}integrated candidate`, `full repository release verification`},
				"references/engentic.md": {`mandatory integration and release gates`},
			},
		},
		{
			name: "reviewer receives applicable manager evidence",
			concepts: map[string][]string{
				"SKILL.md":                   {`worker and manager checks`, `exact-revision evidence`},
				"references/review-brief.md": {`trustworthy manager-owned verification`, `exact candidate revision`, `investigate specific gaps`, `reason.{0,30}identical comprehensive rerun`},
			},
		},
		{
			name: "experiment invalidates an implementation assumption",
			concepts: map[string][]string{
				guide: {`end of an investigation.{0,70}experiment`, `experiment disproves.{0,50}assumption`, `narrow.*reorder or defer`, `record consequential decisions.{0,50}decision log`},
			},
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			for file, patterns := range scenario.concepts {
				body := strings.Join(strings.Fields(strings.ToLower(readSkillMarkdown(t, file))), " ")
				for _, pattern := range patterns {
					if !regexp.MustCompile(pattern).MatchString(body) {
						t.Errorf("%s is missing guidance matching %q", file, pattern)
					}
				}
			}
		})
	}
}

func readSkillMarkdown(t *testing.T, file string) string {
	t.Helper()
	data, err := fs.ReadFile(assets, path.Join("skill", file))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
