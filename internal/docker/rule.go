package docker

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// One invalid part makes Traefik reject a whole rule, so a host is served only
// when all of its rule is valid. The tables below are the matchers of Traefik
// v3.8.3 (pkg/muxer/http, pkg/muxer/tcp and, for the v2 syntax, its gorilla/mux
// fork); TestRuleHostsMatchesTraefik holds them to what a running one accepts.

// matcher is one function of the rule language.
type matcher struct {
	min, max int                       // the argument count; no maximum when max is 0
	check    func(args []string) error // nil when any value will do
}

var ruleMatchers = map[string]map[string]matcher{
	"http.routers": {
		"Host":         {1, 1, each(hostName)},
		"HostRegexp":   {1, 1, each(ascii, isRegexp)},
		"Path":         {1, 1, each(slashed)},
		"PathPrefix":   {1, 1, each(slashed)},
		"PathRegexp":   {1, 1, each(isRegexp)},
		"Header":       {2, 2, nil},
		"HeaderRegexp": {2, 2, valueRegexps},
		"Query":        {1, 2, nil},
		"QueryRegexp":  {1, 2, valueRegexps},
		"Method":       {1, 1, nil},
		"ClientIP":     {1, 1, each(ipOrCIDR)},
	},
	"http.routers v2": {
		"Host":          {1, 0, each(hostNameV2)},
		"HostHeader":    {1, 0, each(hostNameV2)},
		"HostRegexp":    {1, 0, each(ascii, muxTemplate)},
		"Path":          {1, 0, each(slashed, muxTemplate)},
		"PathPrefix":    {1, 0, each(slashed, muxTemplate)},
		"Headers":       {1, 0, pairs},
		"HeadersRegexp": {1, 0, regexpPairs},
		"Query":         {1, 0, queriesV2},
		"Method":        {1, 0, nil},
		"ClientIP":      {1, 0, each(ipOrCIDR)},
	},
	"tcp.routers": {
		"HostSNI":       {1, 1, each(hostName)},
		"HostSNIRegexp": {1, 1, each(ascii, isRegexp)},
		"ALPN":          {1, 1, each(protocol)},
		"ClientIP":      {1, 1, each(ipOrCIDR)},
	},
	"tcp.routers v2": {
		"HostSNI":       {1, 0, each(sniV2)},
		"HostSNIRegexp": {1, 0, each(sniTemplate)},
		"ALPN":          {1, 0, each(protocol)},
		"ClientIP":      {1, 0, each(ipOrCIDR)},
	},
}

// hostMatchers are the matchers whose arguments are hosts.
var hostMatchers = []string{"Host", "HostHeader", "HostSNI"}

// ruleHosts returns the hosts a native rule names, negated ones included, or
// why Traefik rejects the rule. kind is "http.routers" or "tcp.routers"; every
// syntax but "v2" is Traefik's default one.
func ruleHosts(kind, rule, syntax string) ([]string, error) {
	if syntax == "v2" {
		kind += " v2"
	}
	expr, err := parser.ParseExpr(rule)
	if err != nil {
		return nil, err
	}
	var hosts []string
	var read func(ast.Expr) error
	read = func(e ast.Expr) error {
		switch e := e.(type) {
		case *ast.ParenExpr:
			return read(e.X)
		case *ast.UnaryExpr:
			if e.Op == token.NOT {
				return read(e.X)
			}
		case *ast.BinaryExpr:
			if e.Op == token.LAND || e.Op == token.LOR {
				if err := read(e.X); err != nil {
					return err
				}
				return read(e.Y)
			}
		case *ast.CallExpr:
			if fn, ok := e.Fun.(*ast.Ident); ok {
				name, args, err := readMatcher(ruleMatchers[kind], fn.Name, e.Args)
				if slices.Contains(hostMatchers, name) {
					hosts = append(hosts, args...)
				}
				return err
			}
		}
		return errors.New("only matchers, &&, ||, ! and parentheses are allowed")
	}
	if err := read(expr); err != nil {
		return nil, err
	}
	return hosts, nil
}

// readMatcher validates one matcher and returns its name in the table and its
// arguments.
func readMatcher(known map[string]matcher, spelled string, exprs []ast.Expr) (name string, args []string, err error) {
	for name = range known {
		if spells(spelled, name) {
			break
		}
		name = ""
	}
	if name == "" {
		return "", nil, fmt.Errorf("unknown matcher %s", spelled)
	}
	for _, e := range exprs {
		lit, ok := e.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return "", nil, fmt.Errorf("%s takes strings in backticks or double quotes", spelled)
		}
		arg, err := strconv.Unquote(lit.Value)
		if err != nil {
			return "", nil, err
		}
		if arg == "" {
			return "", nil, fmt.Errorf("%s has an empty argument", spelled)
		}
		args = append(args, arg)
	}
	m := known[name]
	if len(args) < m.min || m.max > 0 && len(args) > m.max {
		return "", nil, fmt.Errorf("%s does not take %d argument(s)", spelled, len(args))
	}
	if m.check != nil {
		if err := m.check(args); err != nil {
			return "", nil, fmt.Errorf("%s: %w", spelled, err)
		}
	}
	return name, args, nil
}

// spells reports whether Traefik knows matcher m as name: as written, in lower
// or upper case, or with only its first letter in upper case.
func spells(name, m string) bool {
	return name == m || name == strings.ToLower(m) || name == strings.ToUpper(m) || name == m[:1]+strings.ToLower(m[1:])
}

// each applies every check to every argument.
func each(checks ...func(string) error) func([]string) error {
	return func(args []string) error {
		for _, arg := range args {
			for _, check := range checks {
				if err := check(arg); err != nil {
					return err
				}
			}
		}
		return nil
	}
}

var (
	ruleHostRe   = regexp.MustCompile(`^(\*|(\*\*?\.)?[\w.:-]+)$`)
	ruleHostV2Re = regexp.MustCompile(`^[\w.:-]+$`)
)

func hostName(s string) error {
	if !ruleHostRe.MatchString(s) {
		return fmt.Errorf("%q is not a valid hostname", s)
	}
	return nil
}

func hostNameV2(s string) error {
	if !ruleHostV2Re.MatchString(s) {
		return fmt.Errorf("%q is not a valid hostname", s)
	}
	return nil
}

func sniV2(s string) error {
	if s == "*" {
		return nil
	}
	return hostNameV2(s)
}

func slashed(s string) error {
	if !strings.HasPrefix(s, "/") {
		return fmt.Errorf("%q does not start with /", s)
	}
	return nil
}

func ascii(s string) error {
	if strings.ContainsFunc(s, func(r rune) bool { return r > unicode.MaxASCII }) {
		return fmt.Errorf("%q has non-ASCII characters", s)
	}
	return nil
}

func isRegexp(s string) error {
	_, err := regexp.Compile(s)
	return err
}

func ipOrCIDR(s string) error {
	if net.ParseIP(s) != nil {
		return nil
	}
	_, _, err := net.ParseCIDR(s)
	return err
}

func protocol(s string) error {
	if s == "acme-tls/1" {
		return fmt.Errorf("%q is not allowed", s)
	}
	return nil
}

func pairs(args []string) error {
	if len(args)%2 != 0 {
		return errors.New("a name has no value")
	}
	return nil
}

func regexpPairs(args []string) error {
	if err := pairs(args); err != nil {
		return err
	}
	return valueRegexps(args)
}

// valueRegexps checks the value of each name and value pair.
func valueRegexps(args []string) error {
	for i := 1; i < len(args); i += 2 {
		if err := isRegexp(args[i]); err != nil {
			return err
		}
	}
	return nil
}

// queriesV2 reads "name=value" arguments, or a name and its value apart. No two
// may use one variable.
func queriesV2(args []string) error {
	var parts []string
	for _, arg := range args {
		parts = append(parts, strings.SplitN(arg, "=", 2)...)
	}
	if err := pairs(parts); err != nil {
		return err
	}
	seen := map[string]bool{}
	for i := 0; i < len(parts); i += 2 {
		vars, err := templateVars(parts[i]+"="+parts[i+1], true)
		if err != nil {
			return err
		}
		for _, v := range vars {
			if seen[v] {
				return fmt.Errorf("variable %q is used twice", v)
			}
		}
		for _, v := range vars {
			seen[v] = true
		}
	}
	return nil
}

func muxTemplate(s string) error { _, err := templateVars(s, true); return err }
func sniTemplate(s string) error { _, err := templateVars(s, false); return err }

// templateVars returns the variables of a v2 template, "{name}" or
// "{name:regexp}". Traefik compiles an HTTP one's patterns alone too, and a TCP
// one's only together.
func templateVars(tpl string, alone bool) (vars []string, err error) {
	depth, start, all := 0, 0, ""
	for i := range len(tpl) {
		switch tpl[i] {
		case '{':
			if depth++; depth == 1 {
				start = i + 1
			}
		case '}':
			depth--
			if depth < 0 {
				return nil, fmt.Errorf("unbalanced braces in %q", tpl)
			}
			if depth > 0 {
				continue
			}
			name, pattern, typed := strings.Cut(tpl[start:i], ":")
			if name == "" || typed && pattern == "" {
				return nil, fmt.Errorf("a variable in %q has no name or pattern", tpl)
			}
			if alone {
				if err := isRegexp("^" + pattern + "$"); err != nil {
					return nil, err
				}
			}
			all += fmt.Sprintf("(?P<v%d>%s)", len(vars), pattern)
			vars = append(vars, name)
		}
	}
	if depth != 0 {
		return nil, fmt.Errorf("unbalanced braces in %q", tpl)
	}
	return vars, isRegexp(all)
}
