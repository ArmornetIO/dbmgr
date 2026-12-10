package cli

import "strconv"

// flags is a tiny positional/flag splitter matching the argument style the
// `model` commands already use: `-name value` and bare `--switch`, with
// anything else treated as positional.
//
// Deliberately not the stdlib flag package: these commands accept both single
// and double dashes interchangeably and mix flags with positionals, and
// changing that would break every documented invocation.
type flags struct {
	pairs   map[string]string
	toggles map[string]bool
	pos     []string
}

func newFlags(args []string) *flags {
	f := &flags{pairs: map[string]string{}, toggles: map[string]bool{}}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if len(a) == 0 || a[0] != '-' {
			f.pos = append(f.pos, a)
			continue
		}
		// A flag consumes the next token unless that token is itself a flag.
		if i+1 < len(args) && (len(args[i+1]) == 0 || args[i+1][0] != '-') {
			f.pairs[a] = args[i+1]
			i++
			continue
		}
		f.toggles[a] = true
	}
	return f
}

// str returns the value of name, accepting both -x and --x spellings.
func (f *flags) str(name string) string {
	if v, ok := f.pairs[name]; ok {
		return v
	}
	return f.pairs[altDash(name)]
}

func (f *flags) bool(name string) bool {
	return f.toggles[name] || f.toggles[altDash(name)]
}

func (f *flags) intOr(name string, def int) int {
	if v := f.str(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// positional returns the first non-flag argument.
func (f *flags) positional() string {
	if len(f.pos) == 0 {
		return ""
	}
	return f.pos[0]
}

func (f *flags) positionals() []string { return f.pos }

// altDash maps -x to --x and back so both spellings resolve.
func altDash(name string) string {
	if len(name) > 1 && name[0] == '-' && name[1] == '-' {
		return name[1:]
	}
	return "-" + name
}
