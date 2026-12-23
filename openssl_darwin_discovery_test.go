package main

import (
	"reflect"
	"testing"
)

func TestDarwinOpenSSLFlags(t *testing.T) {
	has := func(paths ...string) func(string) bool {
		return func(p string) bool {
			for _, x := range paths {
				if x == p {
					return true
				}
			}
			return false
		}
	}
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	hdr := "/include/openssl/ssl.h"
	cases := []struct {
		name string
		goos string
		env  map[string]string
		have []string
		want []string
	}{
		{"env wins", "darwin", map[string]string{"OPENSSL_PREFIX": "/x"}, []string{"/x" + hdr, "/opt/homebrew/opt/openssl@3" + hdr}, []string{"-I/x/include", "-L/x/lib"}},
		{"arm brew", "darwin", nil, []string{"/opt/homebrew/opt/openssl@3" + hdr}, []string{"-I/opt/homebrew/opt/openssl@3/include", "-L/opt/homebrew/opt/openssl@3/lib"}},
		{"intel brew", "darwin", nil, []string{"/usr/local/opt/openssl@3" + hdr}, []string{"-I/usr/local/opt/openssl@3/include", "-L/usr/local/opt/openssl@3/lib"}},
		{"absent", "darwin", nil, nil, nil},
		{"linux no-op", "linux", map[string]string{"OPENSSL_PREFIX": "/x"}, []string{"/x" + hdr}, nil},
	}
	for _, c := range cases {
		got := darwinOpenSSLFlags(c.goos, env(c.env), has(c.have...))
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}
