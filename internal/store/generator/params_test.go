package main

import (
	"strings"
	"testing"
)

const header = "-- name: Example :one\n"

func TestNamedQuery(t *testing.T) {
	const inferred = "select id from capture where host = $1;"
	const literals = "select 'é $1', $$ $2 $$, $tag$ $1 $tag$, \"$3\", foo$1, " +
		"/* $4 /* $5 */ */ -- $6\n"
	for _, tt := range []struct {
		name, input, want string
	}{
		{"inferred", inferred, inferred},
		{
			"repeated and nullable",
			"-- params: host, upper_bound?\n-- Keep this explanation.\n" +
				"select $1::text where $2::text is null or $1 < $2;",
			"-- Keep this explanation.\n" +
				"select sqlc.arg(host)::text where sqlc.narg(upper_bound)::text is null " +
				"or sqlc.arg(host) < sqlc.narg(upper_bound);",
		},
		{
			"literals identifiers and comments",
			"-- params: value\n" + literals + "$1::text;",
			literals + "sqlc.arg(value)::text;",
		},
		{
			"multiple digits",
			"-- params: a,b,c,d,e,f,g,h,i,j\nselect $1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$1;",
			"select sqlc.arg(a),sqlc.arg(b),sqlc.arg(c),sqlc.arg(d),sqlc.arg(e)," +
				"sqlc.arg(f),sqlc.arg(g),sqlc.arg(h),sqlc.arg(i),sqlc.arg(j),sqlc.arg(a);",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := namedQuery(header + tt.input)
			if err != nil {
				t.Fatal(err)
			}
			if got != header+tt.want {
				t.Fatalf("got %q, want %q", got, header+tt.want)
			}
		})
	}
}

func TestNamedQueryRejectsInvalidDeclarations(t *testing.T) {
	for _, tt := range []struct {
		input, want string
	}{
		{"select 1;", "first line"},
		{header + "-- params: value, value?\nselect $1, $2;", "duplicate"},
		{header + "-- params: value,\nselect $1;", "invalid parameter name"},
		{header + "-- params: bad name\nselect $1;", "invalid parameter name"},
		{header + "-- params: value\nselect $0;", "invalid parameter $0"},
		{header + "-- params: value\nselect $1, $2;", "invalid parameter $2"},
		{header + "-- params: a, b\nselect $1;", "declared 2 parameters but used 1"},
		{header + "-- params: a, b\nselect $2, $1;", "expected $1 before $2"},
		{header + "-- params: a\n-- params: b\nselect $1;", "directly below"},
		{header + "-- unrelated\n-- params: a\nselect $1;", "directly below"},
	} {
		if _, err := namedQuery(tt.input); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%q: got %v, want error containing %q", tt.input, err, tt.want)
		}
	}
}
