package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/sqlc-dev/oliphant"
)

const paramsPrefix = "-- params:"

var paramName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

func arguments(declaration string) ([]string, error) {
	seen := make(map[string]bool)
	var args []string
	for field := range strings.SplitSeq(declaration, ",") {
		name, nullable := strings.CutSuffix(strings.TrimSpace(field), "?")
		if !paramName.MatchString(name) {
			return nil, fmt.Errorf("invalid parameter name %q", field)
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate parameter %q", name)
		}
		seen[name] = true
		if nullable {
			args = append(args, "sqlc.narg("+name+")")
		} else {
			args = append(args, "sqlc.arg("+name+")")
		}
	}
	return args, nil
}

func namedQuery(source string) (string, error) {
	header, body, _ := strings.Cut(source, "\n")
	if !strings.HasPrefix(header, "-- name: ") {
		return "", fmt.Errorf("expected a sqlc name on the first line")
	}

	// Only PostgreSQL parameter tokens are placeholders. Strings, quoted
	// identifiers and comments can all contain literal dollar signs.
	scan, err := oliphant.Scan(body)
	if err != nil {
		return "", err
	}
	var args []string
	var out strings.Builder
	var start int32
	used := 0
	for _, token := range scan.Tokens {
		text := body[token.Start:token.End]
		switch token.Token {
		case oliphant.Token_SQL_COMMENT:
			declaration, ok := strings.CutPrefix(text, paramsPrefix)
			if !ok {
				continue
			}
			if token.Start != 0 {
				return "", fmt.Errorf("put one %s comment directly below -- name:", paramsPrefix)
			}
			args, err = arguments(declaration)
			if err != nil {
				return "", err
			}
			out.WriteString(header)
			start = token.End
		case oliphant.Token_PARAM:
			if args == nil {
				continue
			}
			n, err := strconv.Atoi(text[1:])
			if err != nil || n < 1 || n > len(args) || text[1] == '0' {
				return "", fmt.Errorf("invalid parameter %s for %d declared names", text, len(args))
			}
			// sqlc assigns numbers by first use. Preserve the binding order
			// seen by clients preparing the handwritten query directly.
			if n > used+1 {
				return "", fmt.Errorf("expected $%d before %s", used+1, text)
			}
			used = max(used, n)
			out.WriteString(body[start:token.Start])
			out.WriteString(args[n-1])
			start = token.End
		}
	}
	if args == nil {
		return source, nil
	}
	if used != len(args) {
		return "", fmt.Errorf("declared %d parameters but used %d", len(args), used)
	}
	out.WriteString(body[start:])
	return out.String(), nil
}
