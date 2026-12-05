package cmd

import "testing"

func TestNewerTag(t *testing.T) {
	testCases := []struct {
		name string
		a    string
		b    string
		want string
	}{
		{name: "no lastApplied yet falls back to baseline", a: "v1.11.3-build20260215", b: "", want: "v1.11.3-build20260215"},
		{name: "no baseline falls back to lastApplied", a: "", b: "v1.11.2-build20260201", want: "v1.11.2-build20260201"},
		{name: "lastApplied newer than baseline wins", a: "v1.11.1-build20260101", b: "v1.11.3-build20260215", want: "v1.11.3-build20260215"},
		{name: "baseline newer than lastApplied wins", a: "v1.11.4-build20260301", b: "v1.11.2-build20260201", want: "v1.11.4-build20260301"},
		{name: "unparsable lastApplied falls back to the valid baseline", a: "v1.11.3-build20260215", b: "not-a-tag", want: "v1.11.3-build20260215"},
		{name: "unparsable baseline falls back to the valid lastApplied", a: "not-a-tag", b: "v1.11.2-build20260201", want: "v1.11.2-build20260201"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := newerTag(testCase.a, testCase.b); got != testCase.want {
				t.Fatalf("newerTag(%q, %q) = %q, want %q", testCase.a, testCase.b, got, testCase.want)
			}
		})
	}
}
