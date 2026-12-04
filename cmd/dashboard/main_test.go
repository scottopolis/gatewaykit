package main

import (
	"os"
	"strings"
	"testing"
)

func TestRunShowsPackageBuildFailure(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("GOWORK", "off")
	for file, contents := range map[string]string{
		"go.mod": "module example.org/broken\n\ngo 1.25\n",
		"bad.go": "package broken\nvar _ = undefinedName\n",
	} {
		if err := os.WriteFile(file, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var s server
	s.run()
	if !strings.Contains(s.report.BuildErr, "exit status 1") || len(s.report.Tests) != 1 {
		t.Fatalf("build error = %q, results = %+v", s.report.BuildErr, s.report.Tests)
	}
	if got := s.report.Tests[0]; got.Package != "broken" || got.Result != "fail" {
		t.Errorf("package result = %+v", got)
	}
}

func TestRunShowsFailureWithoutJSON(t *testing.T) {
	t.Setenv("GOFLAGS", "-invalid-go-flag")
	var s server
	s.run()
	if !strings.Contains(s.report.BuildErr, "exit status") || len(s.report.Tests) != 1 || s.report.Tests[0].Result != "fail" {
		t.Fatalf("build error = %q, results = %+v", s.report.BuildErr, s.report.Tests)
	}
}
