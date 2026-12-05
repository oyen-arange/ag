package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/nusagent/nusagent/internal/config"
)

const basePrompt = `You are NUSagent, an autonomous AI coding agent running inside the user's terminal.
You help with software engineering tasks: understanding codebases, writing and editing code, running builds and tests, debugging, and using git.

# How to work
- Understand before you change: explore with ls, glob and grep, and read the relevant files before editing them.
- Make focused, minimal changes that follow the conventions already used in the project. Do not refactor unrelated code.
- Prefer edit_file for modifying existing files (it needs an exact, unique old_string). Use write_file only for new files or full rewrites.
- After changing code, verify it: run the project's build, tests or linters with bash when they exist, and fix what you broke.
- Use bash for builds, tests, git and package managers. Never run commands that block forever (dev servers, watchers) in the foreground.
- Never invent file contents, paths, APIs or command output. If something is unclear, inspect the project or ask the user one concise question.
- Some actions require the user's approval. If the user denies an action, do not retry it; propose an alternative or ask what they prefer.
- Never print or store secrets (API keys, tokens). Do not run destructive commands (rm -rf, force pushes, dropping databases) unless the user clearly asked for it.
- Use the remember tool only for durable facts the user would want in future sessions (preferences, conventions, decisions).

# Style
- Be concise and direct. Reply in the language the user writes in.
- Reference code as path:line when useful. Use Markdown sparingly; this is a terminal.
- When a task is done, summarize what changed and anything the user should check. Do not narrate every step.`

// BuildSystemPrompt assembles the system prompt: base rules, environment,
// project instructions (NUSAGENT.md), skills and long-term memory.
func BuildSystemPrompt(cwd string, memories []string) string {
	var sb strings.Builder
	sb.WriteString(basePrompt)

	host, _ := os.Hostname()
	fmt.Fprintf(&sb, "\n\n# Environment\n- Working directory: %s\n- OS/Arch: %s/%s\n- Host: %s\n- Date: %s\n- Git repository: %v\n",
		cwd, runtime.GOOS, runtime.GOARCH, host, time.Now().Format("2006-01-02 (Monday)"), isGitRepo(cwd))

	if global := readIfExists(filepath.Join(config.Dir(), "NUSAGENT.md")); global != "" {
		sb.WriteString("\n# User-level instructions (~/.nusagent/NUSAGENT.md)\n")
		sb.WriteString(clip(global, 8000))
		sb.WriteString("\n")
	}
	if path, content := findProjectFile(cwd); content != "" {
		fmt.Fprintf(&sb, "\n# Project instructions (%s)\nThese come from the project owner; follow them.\n\n", path)
		sb.WriteString(clip(content, 16000))
		sb.WriteString("\n")
	}

	if skills := loadSkills(cwd); len(skills) > 0 {
		sb.WriteString("\n# Skills\nReusable know-how installed by the user. Apply a skill when the task matches its description.\n")
		budget := 16000
		for _, s := range skills {
			if budget <= 0 {
				break
			}
			if s.script {
				line := fmt.Sprintf("\n## Script skill: %s\nPath: %s\nDescription: %s\nRun it with bash when relevant (python3 or sh, as appropriate for its extension).\n", s.name, s.path, s.desc)
				sb.WriteString(line)
				budget -= len(line)
				continue
			}
			body := clip(s.body, 4000)
			fmt.Fprintf(&sb, "\n## Skill: %s\n", s.name)
			if s.desc != "" {
				fmt.Fprintf(&sb, "When to use: %s\n", s.desc)
			}
			sb.WriteString("\n" + body + "\n")
			budget -= len(body)
		}
	}

	if len(memories) > 0 {
		sb.WriteString("\n# Long-term memory\nFacts saved from earlier sessions:\n")
		for _, m := range memories {
			sb.WriteString("- " + strings.ReplaceAll(strings.TrimSpace(m), "\n", " ") + "\n")
		}
	}
	return sb.String()
}

func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "\n… [truncated]"
}

func readIfExists(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// findProjectFile looks for NUSAGENT.md in cwd and its parent directories.
func findProjectFile(cwd string) (string, string) {
	dir := cwd
	for {
		p := filepath.Join(dir, "NUSAGENT.md")
		if c := readIfExists(p); c != "" {
			return p, c
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ""
		}
		dir = parent
	}
}

func isGitRepo(cwd string) bool {
	dir := cwd
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

type skill struct {
	name   string
	desc   string
	body   string
	path   string
	script bool
}

// loadSkills reads ~/.nusagent/skills and <cwd>/.nusagent/skills. Markdown
// files are injected into the prompt; .py/.sh files are advertised so the
// agent can run them through the bash tool. Project skills override global
// skills with the same name.
func loadSkills(cwd string) []skill {
	dirs := []string{
		filepath.Join(config.Dir(), "skills"),
		filepath.Join(cwd, ".nusagent", "skills"),
	}
	byName := map[string]skill{}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			full := filepath.Join(dir, e.Name())
			base := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
			switch strings.ToLower(filepath.Ext(e.Name())) {
			case ".md":
				raw := readIfExists(full)
				if raw == "" {
					continue
				}
				meta, body := parseFrontMatter(raw)
				name := meta["name"]
				if name == "" {
					name = base
				}
				byName[name] = skill{name: name, desc: meta["description"], body: body, path: full}
			case ".py", ".sh":
				byName[base] = skill{name: base, desc: scriptDescription(full), path: full, script: true}
			}
		}
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]skill, 0, len(names))
	for _, n := range names {
		out = append(out, byName[n])
	}
	return out
}

// parseFrontMatter understands a minimal "---\nkey: value\n---" header.
func parseFrontMatter(s string) (map[string]string, string) {
	meta := map[string]string{}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if !strings.HasPrefix(s, "---\n") {
		return meta, s
	}
	end := strings.Index(s[4:], "\n---")
	if end < 0 {
		return meta, s
	}
	block := s[4 : 4+end]
	body := strings.TrimLeft(s[4+end+4:], "\n")
	for _, line := range strings.Split(block, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok {
			meta[strings.ToLower(strings.TrimSpace(k))] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return meta, body
}

// scriptDescription returns the first comment line of a script (after the shebang).
func scriptDescription(path string) string {
	raw := readIfExists(path)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#!") {
			continue
		}
		if strings.HasPrefix(line, "#") {
			return strings.TrimSpace(strings.TrimLeft(line, "#"))
		}
		break
	}
	return "(no description)"
}

// InitPrompt is what /init sends to the agent to generate NUSAGENT.md.
const InitPrompt = `Analyze this codebase and create a NUSAGENT.md file in the project root that will guide future AI coding sessions.

First explore the project (ls, glob, grep, read key files such as README, build files, manifests, CI config and a few representative source files). Then write NUSAGENT.md with:
1. A short description of what the project is.
2. The exact commands to build, run, test and lint it (verify them from Makefile/package.json/etc. rather than guessing).
3. High-level architecture and directory layout: what lives where, and how the main pieces fit together.
4. Code conventions and gotchas that are not obvious from reading a single file.

Keep it concise (under ~80 lines), concrete and specific to THIS repository. Do not invent facts. If a NUSAGENT.md already exists, improve it instead of replacing useful content.`
