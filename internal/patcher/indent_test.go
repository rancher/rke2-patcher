package patcher

import (
	"reflect"
	"testing"
)

func TestIsIndented(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
		want  bool
	}{
		{"fully indented", []string{"    image:", "      tag: v1"}, true},
		{"blank lines are ignored", []string{"    image:", "", "      tag: v1"}, true},
		{"one unindented line fails it", []string{"    image:", "tag: v1"}, false},
		{"no lines", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isIndented(tc.lines, indentWidth); got != tc.want {
				t.Errorf("isIndented(%v) = %v, want %v", tc.lines, got, tc.want)
			}
		})
	}
}

func TestIndent(t *testing.T) {
	got := indent([]string{"image:", "", "  tag: v1"}, indentWidth)
	want := []string{"    image:", "", "      tag: v1"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("indent = %v, want %v", got, want)
	}
}

func TestDedent(t *testing.T) {
	// Fully indented: the prefix is stripped, blank lines untouched.
	got := dedent([]string{"    image:", "", "      tag: v1"}, indentWidth)
	want := []string{"image:", "", "  tag: v1"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dedent(fully indented) = %v, want %v", got, want)
	}

	// Partially indented: left unchanged rather than stripping some lines but not others.
	partial := []string{"    image:", "tag: v1"}
	if got := dedent(partial, indentWidth); !reflect.DeepEqual(got, partial) {
		t.Errorf("dedent(partial) = %v, want unchanged %v", got, partial)
	}
}
