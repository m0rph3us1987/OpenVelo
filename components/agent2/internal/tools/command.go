package tools

import "strings"

// The agent often sends one command that mixes a file write with a build
// ("cat > f <<EOF ... EOF" and then "cargo build"). Running all of it in the
// background hides the result of the write; running all of it in the
// foreground blocks the session until the build is done. The helpers below
// split such a command so only the build goes to the background. The split
// happens at newlines and, for simple commands, at top-level ";" and "&&"
// ("perl -pi -e '...' f.rs; cargo test" runs the edit now).

// segment is one top-level statement of a shell command: cmd[start:end],
// ended by sep ("\n", ";", "&&", or "" for the last one).
type segment struct {
	start, end int
	sep        string
}

func (s segment) text(cmd string) string { return cmd[s.start:s.end] }

// splitStatements splits a command into its top-level statements. A newline
// inside quotes, a comment or a here-document body does not end a statement,
// and neither does a newline right after an operator that continues on the
// next line (&&, ||, |). With inline set, top-level ";" and "&&" end a
// statement too; callers only set it for commands without compound
// constructs (see hasCompound), where that split is safe.
func splitStatements(cmd string, inline bool) []segment {
	var segs []segment
	start := 0
	cont := false // the last token continues on the next line
	cut := func(i, n int, sep string) {
		segs = append(segs, segment{start, i, sep})
		start = i + n
	}
	for i := 0; i < len(cmd); {
		c := cmd[i]
		next := byte(0)
		if i+1 < len(cmd) {
			next = cmd[i+1]
		}
		switch {
		case c == '\\':
			i += 2
			cont = false
		case c == '\'':
			i = skipQuoted(cmd, i, '\'')
			cont = false
		case c == '"':
			i = skipQuoted(cmd, i, '"')
			cont = false
		case c == '#' && (i == 0 || isShellSpace(cmd[i-1]) || cmd[i-1] == ';'):
			i = skipToEOL(cmd, i)
		case c == '<' && strings.HasPrefix(cmd[i:], "<<<"):
			i += 3
			cont = false
		case c == '<' && next == '<':
			i = skipHeredoc(cmd, i)
			cont = false
		case c == '\n':
			if !cont {
				cut(i, 1, "\n")
			}
			i++
		case c == ' ' || c == '\t' || c == '\r':
			i++
		case c == '&' && next == '&':
			if inline {
				cut(i, 2, "&&")
			}
			i += 2
			cont = true
		case c == '|':
			if next == '|' {
				i++
			}
			i++
			cont = true
		case c == ';':
			if next == ';' { // the end of a case branch
				i += 2
			} else {
				if inline {
					cut(i, 1, ";")
				}
				i++
			}
			cont = false
		default:
			i++
			cont = false
		}
	}
	return append(segs, segment{start, len(cmd), ""})
}

// compoundWords are the shell words that open or close a compound command;
// splitting such a command at ";" or "&&" would break it.
var compoundWords = map[string]bool{
	"if": true, "then": true, "elif": true, "else": true, "fi": true,
	"for": true, "while": true, "until": true, "do": true, "done": true,
	"case": true, "esac": true, "select": true, "function": true, "{": true, "}": true,
}

// hasCompound reports whether a command uses a compound construct (if, for,
// while, case, functions, braces, subshells, command substitution) outside
// quotes. Only commands without them are split at ";" and "&&".
func hasCompound(cmd string) bool {
	word := func(i int) string {
		j := i
		for j < len(cmd) && !isShellSpace(cmd[j]) && !strings.ContainsRune(";&|()<>'\"", rune(cmd[j])) {
			j++
		}
		return cmd[i:j]
	}
	atWordStart := true
	for i := 0; i < len(cmd); {
		c := cmd[i]
		switch {
		case c == '\\':
			i += 2
			atWordStart = false
			continue
		case c == '\'':
			i = skipQuoted(cmd, i, '\'')
			atWordStart = false
			continue
		case c == '"':
			if q := cmd[i:skipQuoted(cmd, i, '"')]; strings.Contains(q, "$(") || strings.Contains(q, "`") {
				return true
			}
			i = skipQuoted(cmd, i, '"')
			atWordStart = false
			continue
		case c == '<' && strings.HasPrefix(cmd[i:], "<<") && !strings.HasPrefix(cmd[i:], "<<<"):
			i = skipHeredoc(cmd, i)
			atWordStart = true
			continue
		case c == '(' || c == ')' || c == '`':
			return true
		case isShellSpace(c) || c == ';' || c == '&' || c == '|':
			atWordStart = true
			i++
			continue
		}
		if atWordStart {
			w := word(i)
			if compoundWords[w] {
				return true
			}
			if w != "" {
				i += len(w)
				atWordStart = false
				continue
			}
		}
		atWordStart = false
		i++
	}
	return false
}

// skipQuoted returns the offset after the closing quote of the quoted
// string that starts at i.
func skipQuoted(cmd string, i int, quote byte) int {
	i++ // the opening quote
	for i < len(cmd) {
		if cmd[i] == '\\' && quote == '"' {
			i += 2
			continue
		}
		if cmd[i] == quote {
			return i + 1
		}
		i++
	}
	return len(cmd)
}

// skipToEOL returns the offset of the newline that ends the line at i.
func skipToEOL(cmd string, i int) int {
	for i < len(cmd) && cmd[i] != '\n' {
		i++
	}
	return i
}

// skipHeredoc skips a here-document: the delimiter, the rest of the line
// and the body up to the terminator line. It returns the offset of the
// newline that ends the terminator line (the end of the statement).
func skipHeredoc(cmd string, i int) int {
	j := i + 2 // "<<"
	for j < len(cmd) && (cmd[j] == ' ' || cmd[j] == '\t') {
		j++
	}
	delim := ""
	if j < len(cmd) && (cmd[j] == '\'' || cmd[j] == '"' || cmd[j] == '\\') {
		quote := cmd[j]
		j++
		start := j
		for j < len(cmd) && cmd[j] != quote {
			j++
		}
		delim = cmd[start:j]
		if j < len(cmd) {
			j++ // the closing quote
		}
	} else {
		start := j
		for j < len(cmd) && !isShellSpace(cmd[j]) && cmd[j] != ';' && cmd[j] != '&' && cmd[j] != '|' {
			j++
		}
		delim = cmd[start:j]
	}
	delim = strings.TrimPrefix(strings.TrimSpace(delim), "-")

	j = skipToEOL(cmd, j)
	for j < len(cmd) {
		lineEnd := skipToEOL(cmd, j)
		if strings.TrimSpace(cmd[j:lineEnd]) == delim {
			return lineEnd
		}
		if lineEnd >= len(cmd) {
			return len(cmd)
		}
		j = lineEnd + 1
	}
	return len(cmd)
}

func isShellSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// splitBackgroundCommand splits a compound command into the part that runs
// synchronously and the part that goes to the background. Only the last
// statement is backgrounded, and only when the earlier statements are plain
// (no build of their own, no dangling pipe): the agent then sees the result
// of its file writes and the build still does not block. needOK reports that
// the build was chained with "&&": it may only start when the prefix
// succeeded.
func splitBackgroundCommand(cmd string) (prefix, bg string, needOK, ok bool) {
	segs := splitStatements(cmd, !hasCompound(cmd))
	for len(segs) > 0 && strings.TrimSpace(segs[len(segs)-1].text(cmd)) == "" {
		segs = segs[:len(segs)-1]
	}
	if len(segs) < 2 {
		return "", "", false, false
	}
	bg = strings.TrimSpace(segs[len(segs)-1].text(cmd))
	if !isBackgroundTarget(bg) {
		return "", "", false, false
	}
	before := segs[len(segs)-2]
	prefix = cmd[:before.end]
	p := strings.TrimSpace(prefix)
	if p == "" || strings.HasSuffix(p, "|") || strings.HasSuffix(p, "\\") {
		return "", "", false, false
	}
	// The prefix runs in the foreground: it must not contain a build of
	// its own, that would block the session again.
	for _, s := range segs[:len(segs)-1] {
		if isBackgroundTarget(s.text(cmd)) {
			return "", "", false, false
		}
	}
	return prefix, bg, before.sep == "&&", true
}
