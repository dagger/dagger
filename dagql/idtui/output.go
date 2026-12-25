package idtui

import (
	"io"
	"os"
	"sync"

	"charm.land/lipgloss/v2"
	"github.com/muesli/termenv"
	"golang.org/x/term"
)

// NewOutput returns a termenv.Output that will always use color, regardless of
// whether w is a TTY, unless NO_COLOR is explicitly set.
//
// Progrock is opinionated here. Termenv disables colors by default if
// stdout is not a TTY or if the CI env var is set. We don't want that,
// because folks deserve colorful output in CI too.
//
// To disable colors, set NO_COLOR (https://no-color.org/).
func NewOutput(w io.Writer, opts ...termenv.OutputOption) *termenv.Output {
	return termenv.NewOutput(w, append([]termenv.OutputOption{
		termenv.WithProfile(ColorProfile()),
		termenv.WithTTY(true),
	}, opts...)...)
}

// ColorProfile returns Ascii if NO_COLOR (or similar) is set, or if we're being
// driven by an AI agent. Otherwise it returns termenv.ANSI, allowing colors to
// be used.
//
// Most rendering stays in the 16-color terminal palette to respect the user's
// theme. Interactive prompt backgrounds and Markdown table rules are the
// exceptions: after querying the terminal colors, they use subtle blends at
// the supported color depth (see prompt_colors.go). This does not change the
// default profile.
//
// This is process-level and CLI-oriented, so it stays purely env-based: it has
// no FrontendOpts to consult. Engine-side report rendering doesn't need an opt
// here either -- it pins termenv.Ascii explicitly.
func ColorProfile() termenv.Profile {
	if termenv.EnvNoColor() || RunningInAgent() {
		return termenv.Ascii
	} else {
		return termenv.ANSI
	}
}

// agentEnvVars are environment variables whose mere presence indicates the CLI
// is being driven by an AI coding agent rather than a human at a terminal. The
// value isn't parsed -- tools don't agree on its format, only on setting the
// variable. There's no single ratified standard yet, so we check the emerging
// generic conventions plus the tool-specific variables catalogued by Vercel's
// @vercel/detect-agent.
//
// Deliberately omitted: platform signals that are also set for ordinary human
// sessions (e.g. Replit's REPL_ID), and Devin's /opt/.devin marker, which is a
// file rather than an environment variable.
var agentEnvVars = []string{
	// Generic, cross-tool conventions.
	"AI_AGENT",        // Vercel detect-agent standard; set by Claude Code, Cursor, v0, Copilot, ...
	"AGENT",           // Goose, Amp
	"PI_CODING_AGENT", // pi

	// Tool-specific.
	"CLAUDECODE",           // Claude Code
	"CLAUDE_CODE",          // Claude Code
	"CURSOR_AGENT",         // Cursor CLI
	"CURSOR_TRACE_ID",      // Cursor
	"GEMINI_CLI",           // Gemini CLI
	"CODEX_CI",             // OpenAI Codex
	"CODEX_SANDBOX",        // OpenAI Codex
	"CODEX_THREAD_ID",      // OpenAI Codex
	"ANTIGRAVITY_AGENT",    // Antigravity
	"AUGMENT_AGENT",        // Augment CLI
	"OPENCODE_CLIENT",      // OpenCode
	"COPILOT_MODEL",        // GitHub Copilot CLI
	"COPILOT_GITHUB_TOKEN", // GitHub Copilot CLI
	"COPILOT_ALLOW_ALL",    // GitHub Copilot CLI
}

// RunningInAgent reports whether the CLI is being driven by an AI coding agent
// (Claude Code, Cursor, Codex, Gemini, Copilot, pi, Goose, Amp, etc.) rather
// than a human at a terminal. Agents consume the output as text, so escape
// codes are just noise.
//
// This is purely environment detection, and thus only meaningful for the CLI.
// Rendering done INSIDE the engine has no agent env var to sniff (the engine
// is a daemon) but is always assembled for an LLM; that case is expressed with
// dagui.FrontendOpts.AgentStyle instead (see agentStyle).
//
// Memoized: the render loop consults it per row per frame, the environment
// can't change mid-process, and each os.Getenv takes the runtime's env lock.
func RunningInAgent() bool {
	return runningInAgentEnv()
}

var runningInAgentEnv = sync.OnceValue(func() bool {
	return runningInAgent(os.Getenv)
})

func runningInAgent(getenv func(string) string) bool {
	for _, name := range agentEnvVars {
		if getenv(name) != "" {
			return true
		}
	}
	return false
}

var (
	bgOnce    = &sync.Once{}
	hasDarkBG bool
)

type AdaptiveColor struct {
	Light termenv.Color
	Dark  termenv.Color
}

func (c AdaptiveColor) Sequence(bg bool) string {
	if HasDarkBackground() {
		return c.Dark.Sequence(bg)
	}
	return c.Light.Sequence(bg)
}

func HasDarkBackground() bool {
	bgOnce.Do(func() {
		if os.Getenv("FORCE_LIGHT_MODE") != "" ||
			os.Getenv("THEME_MODE") == "light" ||
			os.Getenv("LIGHT") != "" {
			hasDarkBG = false
		} else if os.Getenv("FORCE_DARK_MODE") != "" ||
			os.Getenv("THEME_MODE") == "dark" ||
			os.Getenv("DARK") != "" {
			hasDarkBG = true
		} else if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
			// On Windows Lip Gloss reopens the console for redirected streams.
			// Reading from CONIN$ can then block during package initialization.
			// Use the same dark fallback as a failed background query.
			hasDarkBG = true
		} else {
			hasDarkBG = lipgloss.HasDarkBackground(os.Stdin, os.Stdout)
		}
	})
	return hasDarkBG
}

func hl(st termenv.Style) termenv.Style {
	return st.Reverse()
}
