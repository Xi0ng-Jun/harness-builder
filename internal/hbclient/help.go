package hbclient

import (
	"fmt"
	"io"
	"strings"
)

func (a *arg) metavarText() string {
	if a.metavar != "" {
		return a.metavar
	}
	if a.flag == "" {
		return a.dest
	}
	return strings.ToUpper(a.dest)
}

func (a *arg) invocation() string {
	switch {
	case a.flag == "" && a.remainder:
		return "..."
	case a.flag == "":
		return a.metavarText()
	case a.kind == kBool:
		return a.flag
	case a.kind == kList:
		m := a.metavarText()
		return fmt.Sprintf("%s %s [%s ...]", a.flag, m, m)
	}
	return a.flag + " " + a.metavarText()
}

func (p *parser) choices() string {
	names := make([]string, len(p.subs))
	for i, sub := range p.subs {
		names[i] = sub.name
	}
	return "{" + strings.Join(names, ",") + "}"
}

// usage renders "usage: PROG [-h] OPTIONS POSITIONALS" like argparse.
func (p *parser) usage() string {
	parts := []string{"[-h]"}
	for i := 0; i < len(p.args); i++ {
		a := p.args[i]
		if a.flag == "" {
			continue
		}
		if a.group == 0 {
			if a.required {
				parts = append(parts, a.invocation())
			} else {
				parts = append(parts, "["+a.invocation()+"]")
			}
			continue
		}
		members := []string{a.invocation()}
		for i+1 < len(p.args) && p.args[i+1].group == a.group {
			i++
			members = append(members, p.args[i].invocation())
		}
		parts = append(parts, "["+strings.Join(members, " | ")+"]")
	}
	for _, a := range p.positionals() {
		parts = append(parts, a.invocation())
	}
	if p.subDest != "" {
		parts = append(parts, p.choices(), "...")
	}
	return "usage: " + p.prog + " " + strings.Join(parts, " ") + "\n"
}

func helpLine(w io.Writer, left, help string) {
	if help == "" {
		fmt.Fprintf(w, "  %s\n", left)
		return
	}
	if len(left) <= 20 {
		fmt.Fprintf(w, "  %-22s%s\n", left, help)
		return
	}
	fmt.Fprintf(w, "  %s\n  %-22s%s\n", left, "", help)
}

func (p *parser) writeHelp(w io.Writer) {
	io.WriteString(w, p.usage())
	if p.description != "" {
		fmt.Fprintf(w, "\n%s\n", strings.TrimRight(p.description, "\n"))
	} else if p.help != "" {
		fmt.Fprintf(w, "\n%s\n", p.help)
	}
	pos := p.positionals()
	if len(pos) > 0 || p.subDest != "" {
		io.WriteString(w, "\npositional arguments:\n")
		for _, a := range pos {
			helpLine(w, a.metavarText(), a.help)
		}
		if p.subDest != "" {
			helpLine(w, p.choices(), "")
			for _, sub := range p.subs {
				helpLine(w, "  "+sub.name, sub.help)
			}
		}
	}
	io.WriteString(w, "\noptions:\n")
	helpLine(w, "-h, --help", "show this help message and exit")
	for _, a := range p.args {
		if a.flag != "" {
			helpLine(w, a.invocation(), a.help)
		}
	}
}

// report prints a usage error or help and returns the exit status.
func report(err error, stdout, stderr io.Writer) int {
	switch e := err.(type) {
	case *helpRequest:
		e.p.writeHelp(stdout)
		return 0
	case *usageError:
		io.WriteString(stderr, e.p.usage())
		fmt.Fprintf(stderr, "%s: error: %s\n", e.p.prog, e.msg)
		return 2
	}
	fmt.Fprintf(stderr, "hb: %s\n", err)
	return 1
}

func (e *usageError) Error() string  { return e.msg }
func (e *helpRequest) Error() string { return "help requested" }
