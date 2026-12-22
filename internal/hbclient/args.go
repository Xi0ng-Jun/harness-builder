package hbclient

// A small argparse work-alike: the same option syntax (intermixed options,
// --opt=value, unique prefixes, --, nargs='+', REMAINDER), the same error
// texts and exit statuses (2 for usage errors, 0 for --help).

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

type kind int

const (
	kString kind = iota
	kBool
	kFloat
	kInt
	kJSON
	kList // nargs='+'
)

// arg is one argparse action: a positional when flag is empty.
type arg struct {
	flag      string
	dest      string
	kind      kind
	metavar   string
	required  bool
	suppress  bool // default=argparse.SUPPRESS: absent unless given
	def       any
	choices   []string
	group     int // mutually exclusive group, 0 for none
	remainder bool
	help      string
}

type parser struct {
	name, prog  string
	help        string // one line, shown in the parent's list
	description string
	args        []arg
	subDest     string
	subs        []*parser
}

type usageError struct {
	p   *parser
	msg string
}

type helpRequest struct{ p *parser }

var negativeNumber = regexp.MustCompile(`^-\d+$|^-\d*\.\d+$`)

func (p *parser) positionals() []arg {
	var out []arg
	for _, a := range p.args {
		if a.flag == "" {
			out = append(out, a)
		}
	}
	return out
}

// lookup finds an option by exact name or unique prefix (allow_abbrev).
func (p *parser) lookup(flag string) (*arg, bool, error) {
	if flag == "-h" || flag == "--help" {
		return nil, true, nil
	}
	var hits []string
	var found *arg
	for i := range p.args {
		a := &p.args[i]
		if a.flag == "" {
			continue
		}
		if a.flag == flag {
			return a, false, nil
		}
		if strings.HasPrefix(flag, "--") && strings.HasPrefix(a.flag, flag) {
			hits, found = append(hits, a.flag), a
		}
	}
	if strings.HasPrefix(flag, "--") && len(flag) > 2 && strings.HasPrefix("--help", flag) {
		hits, found = append([]string{"--help"}, hits...), nil
	}
	switch len(hits) {
	case 0:
		return nil, false, nil
	case 1:
		return found, found == nil, nil
	}
	return nil, false, fmt.Errorf("ambiguous option: %s could match %s", flag, strings.Join(hits, ", "))
}

// optional reports whether s is an option string, as argparse classifies it.
func (p *parser) optional(s string) bool {
	if !strings.HasPrefix(s, "-") || s == "-" || s == "--" {
		return false
	}
	flag, _, _ := strings.Cut(s, "=")
	if a, help, err := p.lookup(flag); a != nil || help || err != nil {
		return true
	}
	if negativeNumber.MatchString(s) || strings.Contains(s, " ") {
		return false
	}
	return true
}

func (p *parser) fail(format string, args ...any) error {
	return &usageError{p, fmt.Sprintf(format, args...)}
}

func (p *parser) convert(a *arg, value string) (any, error) {
	switch a.kind {
	case kFloat:
		f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || f-f != 0 { // reject NaN and infinities
			return nil, p.fail("argument %s: invalid float value: %s", a.flag, pyRepr(value))
		}
		return f, nil
	case kInt:
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			return nil, p.fail("argument %s: invalid int value: %s", a.flag, pyRepr(value))
		}
		return n, nil
	case kJSON:
		v, err := decodeOrdered([]byte(value))
		if err != nil {
			return nil, p.fail("argument %s: invalid loads value: %s", a.flag, pyRepr(value))
		}
		return v, nil
	}
	if a.choices != nil && !contains(a.choices, value) {
		quoted := make([]string, len(a.choices))
		for i, c := range a.choices {
			quoted[i] = pyRepr(c)
		}
		return nil, p.fail("argument %s: invalid choice: %s (choose from %s)", a.name(), pyRepr(value), strings.Join(quoted, ", "))
	}
	return value, nil
}

func (a *arg) name() string {
	if a.flag != "" {
		return a.flag
	}
	return a.dest
}

func contains(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

// parse fills ns like parse_known_args and returns unrecognized arguments.
func (p *parser) parse(argv []string, ns *object) ([]string, error) {
	for _, a := range p.args {
		if !a.suppress {
			ns.set(a.dest, a.def)
		}
	}
	if p.subDest != "" {
		ns.set(p.subDest, nil)
	}
	pos := p.positionals()
	seen := map[string]bool{}
	var extras []string
	next, literal := 0, false
	for i := 0; i < len(argv); i++ {
		s := argv[i]
		if next < len(pos) && pos[next].remainder {
			ns.set(pos[next].dest, append([]string{}, argv[i:]...))
			seen[pos[next].dest] = true
			next++
			break
		}
		if !literal && s == "--" {
			literal = true
			continue
		}
		if !literal && p.optional(s) {
			n, err := p.option(argv, i, ns, seen, &extras)
			if err != nil {
				return nil, err
			}
			i += n
			continue
		}
		if p.subDest != "" {
			return p.subcommand(s, argv[i+1:], ns, extras)
		}
		if next < len(pos) {
			value, err := p.convert(&pos[next], s)
			if err != nil {
				return nil, err
			}
			ns.set(pos[next].dest, value)
			seen[pos[next].dest] = true
			next++
		} else {
			extras = append(extras, s)
		}
	}
	if next < len(pos) && pos[next].remainder {
		ns.set(pos[next].dest, []string{})
		seen[pos[next].dest] = true
	}
	var missing []string
	for _, a := range p.args {
		if !seen[a.dest] && (a.required || a.flag == "" && !a.remainder) {
			missing = append(missing, a.name())
		}
	}
	if p.subDest != "" {
		missing = append(missing, p.subDest)
	}
	if len(missing) > 0 {
		return nil, p.fail("the following arguments are required: %s", strings.Join(missing, ", "))
	}
	return extras, nil
}

func (p *parser) subcommand(name string, rest []string, ns *object, extras []string) ([]string, error) {
	for _, sub := range p.subs {
		if sub.name == name {
			ns.set(p.subDest, name)
			var subNs object
			more, err := sub.parse(rest, &subNs)
			if err != nil {
				return nil, err
			}
			for _, m := range subNs {
				ns.set(m.key, m.value)
			}
			return append(extras, more...), nil
		}
	}
	names := make([]string, len(p.subs))
	for i, sub := range p.subs {
		names[i] = pyRepr(sub.name)
	}
	return nil, p.fail("argument %s: invalid choice: %s (choose from %s)", p.subDest, pyRepr(name), strings.Join(names, ", "))
}

// option consumes the option at argv[i] and returns how many extra items it used.
func (p *parser) option(argv []string, i int, ns *object, seen map[string]bool, extras *[]string) (int, error) {
	s := argv[i]
	flag, value, explicit := s, "", false
	if strings.HasPrefix(s, "--") {
		flag, value, explicit = strings.Cut(s, "=")
	}
	a, help, err := p.lookup(flag)
	if err != nil {
		return 0, p.fail("%s", err)
	}
	if help {
		return 0, &helpRequest{p}
	}
	if a == nil {
		*extras = append(*extras, s)
		return 0, nil
	}
	if a.group != 0 {
		for _, other := range p.args {
			if other.group == a.group && other.dest != a.dest && seen[other.dest] {
				return 0, p.fail("argument %s: not allowed with argument %s", a.flag, other.flag)
			}
		}
	}
	used := 0
	var result any
	switch {
	case a.kind == kBool:
		if explicit {
			return 0, p.fail("argument %s: ignored explicit argument %s", a.flag, pyRepr(value))
		}
		result = true
	case a.kind == kList:
		var values []string
		if explicit {
			values = []string{value}
		} else {
			for j := i + 1; j < len(argv) && argv[j] != "--" && !p.optional(argv[j]); j++ {
				values = append(values, argv[j])
			}
			used = len(values)
		}
		if len(values) == 0 {
			return 0, p.fail("argument %s: expected at least one argument", a.flag)
		}
		result = values
	default:
		if !explicit {
			if i+1 >= len(argv) || argv[i+1] == "--" || p.optional(argv[i+1]) {
				return 0, p.fail("argument %s: expected one argument", a.flag)
			}
			value, used = argv[i+1], 1
		}
		if result, err = p.convert(a, value); err != nil {
			return 0, err
		}
	}
	ns.set(a.dest, result)
	seen[a.dest] = true
	return used, nil
}

// pyRepr quotes s like Python's repr(str) for printable text.
func pyRepr(s string) string {
	quote := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		quote = `"`
	}
	var b strings.Builder
	b.WriteString(quote)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case string(r) == quote:
			b.WriteString(`\` + quote)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteString(quote)
	return b.String()
}
