package lint

import (
	"path"
	"regexp"
	"strings"
	"unicode"
)

var testIDsReference = regexp.MustCompile(`\$MQ_TEST_IDS_FILE\b|\$\{MQ_TEST_IDS_FILE\}`)
var assignment = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z_0-9]*=`)

type shellWord struct {
	value   string
	dynamic bool
}

// shellCommands recognizes literal commands without evaluating shell expansions.
func shellCommands(script string) [][]shellWord {
	var commands [][]shellWord
	var command []shellWord
	var word strings.Builder
	var quote rune
	var inWord, dynamic bool
	flushWord := func() {
		if inWord {
			command = append(command, shellWord{word.String(), dynamic})
			word.Reset()
			inWord = false
			dynamic = false
		}
	}
	flushCommand := func() {
		flushWord()
		if len(command) != 0 {
			commands = append(commands, command)
			command = nil
		}
	}
	chars := []rune(script)
	for i := 0; i < len(chars); i++ {
		c := chars[i]
		switch {
		case c == '\\' && quote != '\'' && i+1 < len(chars):
			next := chars[i+1]
			if quote == 0 || strings.ContainsRune("\"\\$`\n", next) {
				i++
				if next != '\n' {
					inWord = true
					word.WriteRune(next)
				}
			} else {
				word.WriteRune(c)
			}
		case c == '$' && i+1 < len(chars) && chars[i+1] == '{' && i+2 < len(chars) && chars[i+2] == '{':
			end := strings.Index(string(chars[i+3:]), "}}")
			if end >= 0 {
				length := len([]rune(string(chars[i+3:])[:end]))
				word.WriteString(string(chars[i : i+length+5]))
				i += length + 4
				inWord, dynamic = true, true
			} else {
				word.WriteRune(c)
				inWord = true
			}
		case quote != '\'' && (c == '`' || c == '$' && i+1 < len(chars) && strings.ContainsRune("({", chars[i+1])):
			start := i
			if c == '$' {
				i++
			}
			i = expansionEnd(chars, i)
			word.WriteString(string(chars[start : i+1]))
			inWord, dynamic = true, true
		case c == '$' && quote != '\'' && i+1 < len(chars) && (unicode.IsLetter(chars[i+1]) || strings.ContainsRune("_0123456789@*#?$!-", chars[i+1])):
			word.WriteRune(c)
			inWord, dynamic = true, true
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				word.WriteRune(c)
			}
		case c == '\'' || c == '"':
			quote = c
			inWord = true
		case c == '#' && !inWord:
			for i+1 < len(chars) && chars[i+1] != '\n' {
				i++
			}
		case strings.ContainsRune("\n;|&", c):
			flushCommand()
		case unicode.IsSpace(c):
			flushWord()
		default:
			inWord = true
			word.WriteRune(c)
		}
	}
	if quote == 0 {
		flushCommand()
	}
	return commands
}

// expansionEnd keeps command substitutions and parameter expansions in one
// word, even when their contents have quotes or shell separators.
func expansionEnd(chars []rune, start int) int {
	opener := chars[start]
	closer := map[rune]rune{'(': ')', '{': '}', '`': '`'}[opener]
	var quote rune
	for i := start + 1; i < len(chars); i++ {
		c := chars[i]
		switch {
		case c == '\\' && quote != '\'' && i+1 < len(chars):
			i++
		case quote == 0 && c == closer:
			return i
		case quote != '\'' && c == '$' && i+1 < len(chars) && strings.ContainsRune("({", chars[i+1]):
			i = expansionEnd(chars, i+1)
		case quote == 0 && c == opener:
			i = expansionEnd(chars, i)
		case quote != 0 && c == quote:
			quote = 0
		case quote == 0 && (c == '\'' || c == '"'):
			quote = c
		}
	}
	return len(chars) - 1
}

func mqArgs(command []shellWord) ([]shellWord, bool) {
	for len(command) > 0 && (assignment.MatchString(command[0].value) || command[0].value == "env" || command[0].value == "command") {
		command = command[1:]
	}
	if len(command) >= 2 && path.Base(command[0].value) == "mq" && !command[1].dynamic {
		return command[1:], true
	}
	return nil, false
}

type option struct {
	name, value string
	dynamic     bool
}

func reportOptions(args []shellWord) ([]option, bool) {
	var options []option
	for len(args) != 0 {
		arg := args[0].value
		dynamic := args[0].dynamic
		args = args[1:]
		name, value, equal := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if dynamic && (!equal || strings.ContainsAny(name, "$`")) {
			return options, true
		}
		if !strings.HasPrefix(arg, "-") || arg == "--" {
			break
		}
		switch name {
		case "start":
			if !equal {
				value = "true"
			}
		case "job", "whole", "junit", "rerun", "test-id":
			if !equal && len(args) != 0 && !strings.HasPrefix(args[0].value, "-") {
				value, dynamic = args[0].value, args[0].dynamic
				args = args[1:]
			}
		}
		options = append(options, option{name, value, dynamic})
	}
	return options, false
}
