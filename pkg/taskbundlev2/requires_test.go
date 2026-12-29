package taskbundlev2

import (
	"strings"
	"testing"
)

func TestAPayloadRunsOnTheVersionsThatItRequires(t *testing.T) {
	for _, c := range []struct {
		requires, reported string
		want               string // in the error, or "" if it runs
	}{
		{"", "", ""},
		{"  ", "Python 3.12.3", ""},
		{">=3.11,<3.14", "Python 3.11.0", ""},
		{">=3.11,<3.14", "Python 3.13.9", ""},
		{" >= 3.11 , < 3.14 ", "Python 3.12.3", ""},
		{">=3.11,<3.14", "Python 3.9.18", "requires python >=3.11,<3.14, and this machine has 3.9.18"},
		{">=3.11,<3.14", "Python 3.14.0", "has 3.14.0"},
		{">=3.11,<3.14", "Python 3.14", "has 3.14"},
		{">=3.11.0", "Python 3.11", ""},
		{">=3.11.4", "Python 3.11", "has 3.11"},
		{">=20", "v20.20.2", ""},
		{">=22", "v20.20.2", "has 20.20.2"},
		{">=21", "openjdk 21.0.1 2023-10-17", ""},
		{">=21", "openjdk 21 2023-09-19", ""},
		{">=21", "openjdk 17.0.9 2023-10-17", "has 17.0.9"},
		{">=21", "a runtime", `does not say its version: "a runtime"`},
		{"3.11", "Python 3.11.0", "is not a range"},
	} {
		err := (&Payload{Runtime: RuntimePython, Requires: c.requires}).CheckVersion(c.reported)
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q on %q: %v, want %q", c.requires, c.reported, err, c.want)
		}
	}
}

func TestARangeThatCannotBeReadIsRefused(t *testing.T) {
	m := validManifest()
	m.Payloads[0].Requires = ">=3.11,<3.14"
	if err := m.Validate(); err != nil {
		t.Error(err)
	}
	for _, requires := range []string{"3.11", "==3.11", "<=3.11", ">3.11", "~=3.11", ">=3.11,", ">=", ">=3.x", ">=3..1", ">=3.11 <4", ">=12345678901"} {
		m.Payloads[0].Requires = requires
		if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "is not a range") {
			t.Errorf("%q: %v", requires, err)
		}
	}
}
