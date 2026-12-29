// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

// Package envfile reads the env files of a Compose install. Two programs read them by different
// rules, so it offers both: Generated for the values the API and the launcher take from .env
// themselves, and Compose for the settings Compose puts into a container's environment.
package envfile

import (
	"iter"
	"strings"
)

// assignments yields the key and the raw, trimmed value of each line that assigns one, splitting it
// on the first of separators. Blank lines and comments are skipped, and an `export ` prefix is
// accepted.
func assignments(content []byte, separators string) iter.Seq2[string, string] {
	return func(yield func(key, value string) bool) {
		for line := range strings.Lines(string(content)) {
			line = strings.TrimPrefix(strings.TrimSpace(line), "export ")
			i := strings.IndexAny(line, separators)
			if i < 0 || strings.HasPrefix(line, "#") {
				continue
			}
			if !yield(strings.TrimSpace(line[:i]), strings.TrimSpace(line[i+1:])) {
				return
			}
		}
	}
}

// Generated returns the values of content as core/envfile takes them: the last one that is not
// empty wins, and a comment after a value is part of it. A value keeps its quotes, so a copy of it
// reads the same.
func Generated(content []byte) map[string]string {
	env := map[string]string{}
	for key, value := range assignments(content, "=") {
		if value != "" && value != `""` && value != "''" {
			env[key] = value
		}
	}
	return env
}

// Compose returns the values a container gets from env_file entries naming files in this order: the
// last line wins, also when it is empty. Quotes are removed, and so is a comment after a space. A
// comment right after the equals sign is the value, as Compose has it. References to other
// variables are not resolved; such a value is returned as it is written.
func Compose(files ...[]byte) map[string]string {
	env := map[string]string{}
	for _, content := range files {
		for key, value := range assignments(content, "=:") {
			env[key] = composeValue(value)
		}
	}
	return env
}

func composeValue(raw string) string {
	if raw != "" && (raw[0] == '"' || raw[0] == '\'') {
		if end := strings.IndexByte(raw[1:], raw[0]); end >= 0 {
			return raw[1 : 1+end]
		}
	}
	value, _, _ := strings.Cut(raw, " #")
	return strings.TrimSpace(value)
}
