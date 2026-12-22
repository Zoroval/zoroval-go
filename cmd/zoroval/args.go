package main

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The flags work as in the other Zoroval command lines, which the standard flag package does not
// allow: options after the path, --opt=value, and a unique start of a long option.

type option struct {
	flags []string // the first one names the value
	on    bool     // takes no value
	value string   // default
	help  string
}

type commandSpec struct {
	name, help string
	positional string
	options    []option
}

type values map[string]string

type helpText string

func (h helpText) Error() string { return string(h) }

type usageError struct{ message, usage string }

func (e *usageError) Error() string { return e.message }

var negativeNumber = regexp.MustCompile(`^-\d+$|^-\d*\.\d+$`)

func (o option) metavar() string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimLeft(o.flags[0], "-"), "-", "_"))
}

func (c commandSpec) usage() string {
	parts := []string{"usage: zoroval " + c.name + " [-h]"}
	for _, o := range c.options {
		if o.on {
			parts = append(parts, "["+o.flags[0]+"]")
		} else {
			parts = append(parts, "["+o.flags[0]+" "+o.metavar()+"]")
		}
	}
	if c.positional != "" {
		parts = append(parts, "["+c.positional+"]")
	}
	return strings.Join(parts, " ")
}

func (c commandSpec) helpText() helpText {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n%s\n\n", c.usage(), c.help)
	if c.positional != "" {
		fmt.Fprintf(&b, "positional arguments:\n  %s\n\n", c.positional)
	}
	b.WriteString("options:\n  -h, --help            show this help message and exit\n")
	for _, o := range c.options {
		head := strings.Join(o.flags, ", ")
		if !o.on {
			head += " " + o.metavar()
		}
		fmt.Fprintf(&b, "  %-21s %s\n", head, o.help)
	}
	return helpText(b.String())
}

func (c commandSpec) find(name string) (*option, *usageError) {
	var match *option
	var names []string
	for i := range c.options {
		for _, flag := range c.options[i].flags {
			if flag == name {
				return &c.options[i], nil
			}
			if strings.HasPrefix(name, "--") && strings.HasPrefix(flag, name) {
				match = &c.options[i]
				names = append(names, flag)
			}
		}
	}
	if len(names) > 1 {
		return nil, &usageError{fmt.Sprintf("ambiguous option: %s could match %s", name, strings.Join(names, ", ")), c.usage()}
	}
	return match, nil
}

func (c commandSpec) parse(argv []string) (values, error) {
	v := values{}
	for _, o := range c.options {
		v[o.flags[0]] = o.value
	}
	var positional, unknown []string
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" {
			positional = append(positional, argv[i+1:]...)
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") || negativeNumber.MatchString(arg) {
			positional = append(positional, arg)
			continue
		}
		if arg == "-h" || arg == "--help" {
			return nil, c.helpText()
		}
		name, inline, hasInline := arg, "", false
		if strings.HasPrefix(arg, "--") {
			name, inline, hasInline = strings.Cut(arg, "=")
		}
		o, err := c.find(name)
		if err != nil {
			return nil, err
		}
		if o == nil {
			unknown = append(unknown, name)
			continue
		}
		label := strings.Join(o.flags, "/")
		if o.on {
			if hasInline {
				return nil, &usageError{"argument " + label + ": takes no value", c.usage()}
			}
			v[o.flags[0]] = "true"
			continue
		}
		if !hasInline {
			if i+1 >= len(argv) || (strings.HasPrefix(argv[i+1], "-") && argv[i+1] != "-" && !negativeNumber.MatchString(argv[i+1])) {
				return nil, &usageError{"argument " + label + ": expected one argument", c.usage()}
			}
			i++
			inline = argv[i]
		}
		v[o.flags[0]] = inline
	}
	if c.positional != "" && len(positional) > 0 {
		v[c.positional] = positional[0]
		positional = positional[1:]
	}
	if unknown = append(unknown, positional...); len(unknown) > 0 {
		return nil, &usageError{"unrecognized arguments: " + strings.Join(unknown, " "), c.usage()}
	}
	return v, nil
}

func parseArgs(argv []string, commands []commandSpec, version string) (string, values, error) {
	var names []string
	for _, c := range commands {
		names = append(names, c.name)
	}
	top := "usage: zoroval [-h] [--version] {" + strings.Join(names, ",") + "} ..."
	if len(argv) == 0 {
		return "", nil, &usageError{"the following arguments are required: command", top}
	}
	switch arg := argv[0]; {
	case arg == "-h" || arg == "--help":
		var b strings.Builder
		fmt.Fprintf(&b, "%s\n\nSet up and check Zoroval tracing.\n\ncommands:\n", top)
		for _, c := range commands {
			fmt.Fprintf(&b, "  %-8s%s\n", c.name, c.help)
		}
		b.WriteString("\noptions:\n  -h, --help  show this help message and exit\n  --version   show the version and exit\n")
		return "", nil, helpText(b.String())
	case arg == "--version":
		return "", nil, helpText("zoroval " + version + "\n")
	case strings.HasPrefix(arg, "-"):
		return "", nil, &usageError{"unrecognized arguments: " + arg, top}
	}
	for _, c := range commands {
		if c.name == argv[0] {
			v, err := c.parse(argv[1:])
			return c.name, v, err
		}
	}
	return "", nil, &usageError{fmt.Sprintf("invalid command: '%s' (choose from %s)", argv[0], strings.Join(names, ", ")), top}
}

// seconds reads a number option. A wrong one is a usage error.
func seconds(v values, flag, command string) (time.Duration, *usageError) {
	n, err := strconv.ParseFloat(strings.TrimSpace(v[flag]), 64)
	if err != nil || math.IsNaN(n) || math.Abs(n) > 1e8 {
		return 0, &usageError{fmt.Sprintf("argument %s: invalid number of seconds: '%s'", flag, v[flag]), "usage: zoroval " + command + " [-h] ..."}
	}
	return time.Duration(n * float64(time.Second)), nil
}
