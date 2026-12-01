package main

import (
	"reflect"
	"testing"
)

func TestParseDotenv(t *testing.T) {
	got, err := parseDotenv([]byte("# comment\n\nA=1\nexport B=x=y\nC=\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"A": "1", "B": "x=y", "C": ""}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if _, err := parseDotenv([]byte("NOT_A_PAIR\n")); err == nil {
		t.Fatal("expected error for line without =")
	}
}

func TestCompare(t *testing.T) {
	desired := map[string]string{"NEW": "1", "CHANGED": "2", "SAME": "3"}
	actual := map[string]envRow{
		"CHANGED":          {Key: "CHANGED", Value: "old"},
		"SAME":             {Key: "SAME", Value: "3"},
		"STALE":            {Key: "STALE", Value: "x", UUID: "u1"},
		"SERVICE_FQDN_API": {Key: "SERVICE_FQDN_API", Value: "x"},
	}
	c := compare(desired, actual, nil, []string{"SERVICE_FQDN_"})
	if !reflect.DeepEqual(c.New, []string{"NEW"}) ||
		!reflect.DeepEqual(c.Changed, []string{"CHANGED"}) ||
		!reflect.DeepEqual(c.Same, []string{"SAME"}) ||
		len(c.Extra) != 1 || c.Extra[0].Key != "STALE" ||
		!reflect.DeepEqual(c.External, []string{"SERVICE_FQDN_API"}) {
		t.Fatalf("unexpected change set: %+v", c)
	}
}

func TestNormalizeArgs(t *testing.T) {
	got := normalizeArgs([]string{"production", "--app", "api", "--force"})
	want := []string{"--app", "api", "--force", "production"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestIsSOPSSecretFile(t *testing.T) {
	for path, want := range map[string]bool{
		"prod/api/secrets.env":     true,
		"prod/api/secrets.dev.env": true,
		"prod/api/config.env":      false,
		"prod/api/secrets.yaml":    false,
	} {
		if got := isSOPSSecretFile(path); got != want {
			t.Errorf("%s: got %v, want %v", path, got, want)
		}
	}
}
