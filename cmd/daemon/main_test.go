package main

import (
	"reflect"
	"testing"
)

const defaultConfig = "/etc/anchor/anchor.toml"

// Spec 14 tests 11 and 12: the commands, and the existing invocation unchanged.
func TestParseArgs(t *testing.T) {
	cases := []struct {
		args []string
		want invocation
	}{
		{nil, invocation{config: defaultConfig}},
		{[]string{"--daemon"}, invocation{config: defaultConfig, daemon: true}},
		{[]string{"-config", "/tmp/a.toml", "--dry"}, invocation{config: "/tmp/a.toml", dry: true}},
		{[]string{"members"}, invocation{command: "members", config: defaultConfig}},
		{[]string{"members", "-l", "-config", "/tmp/a.toml", "home/production/es"},
			invocation{command: "members", config: "/tmp/a.toml", long: true, node: "home/production/es"}},
		{[]string{"forget", "es-01"}, invocation{command: "forget", config: defaultConfig, hosts: []string{"es-01"}}},
		{[]string{"forget", "-node", "home/production/es", "es-01", "3f9a2c1"},
			invocation{command: "forget", config: defaultConfig, node: "home/production/es", hosts: []string{"es-01", "3f9a2c1"}}},
	}
	for _, c := range cases {
		got, err := parseArgs(c.args)
		if err != nil {
			t.Errorf("%v: %v", c.args, err)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v: got %+v, want %+v", c.args, got, c.want)
		}
	}
}

func TestParseArgs_UsageErrors(t *testing.T) {
	for _, args := range [][]string{
		{"--dry", "--daemon"},
		{"forget"},
		{"forget", "-node", "home/production/es"},
		{"frobnicate"},
		{"members", "--daemon"},
		{"members", "--dry"},
		{"forget", "--daemon", "es-01"},
		{"forget", "--dry", "es-01"},
		{"--dry", "members"},
		{"--daemon", "forget", "es-01"},
		{"members", "a", "b"},
	} {
		if _, err := parseArgs(args); err == nil {
			t.Errorf("%v: want a usage error", args)
		}
	}
}
