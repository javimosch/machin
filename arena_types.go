package main

import "strings"

// arena_types.go — what a declared type can reach, for the arena passes.
//
// A type graph is walked once per struct name, never once per path: a struct with
// several fields of its own type, or a chain of structs each holding the next one
// many times, would otherwise cost fields^depth. There is no depth limit.

type arenaTraits struct {
	copied bool // strings, bytes, slices or maps, through struct fields only
	shares bool // slices or maps, through struct fields only
	bare   bool // a channel or closure, through fields, elements or map values
	isChan bool // a channel, through fields, elements, map keys or map values
}

// arenaStructTraits returns the traits of struct name, computed once.
func arenaStructTraits(c *Checker, name string) arenaTraits {
	if t, ok := c.arenaTraits[name]; ok {
		return t
	}
	var t arenaTraits
	// direct: reached through struct fields only; val: not through a map key
	type step struct {
		tn          string
		direct, val bool
	}
	seen := map[step]bool{}
	todo := []step{{name, true, true}}
	for len(todo) > 0 {
		s := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if seen[s] {
			continue
		}
		seen[s] = true
		switch {
		case s.tn == "string" || s.tn == "bytes":
			t.copied = t.copied || s.direct
		case s.tn == "func":
			t.bare = t.bare || s.val
		case strings.HasPrefix(s.tn, "chan "):
			t.bare = t.bare || s.val
			t.isChan = true
		case strings.HasPrefix(s.tn, "[]"):
			t.copied = t.copied || s.direct
			t.shares = t.shares || s.direct
			todo = append(todo, step{s.tn[2:], false, s.val})
		case strings.HasPrefix(s.tn, "map["):
			t.copied = t.copied || s.direct
			t.shares = t.shares || s.direct
			if k, v, err := splitMapType(s.tn); err == nil {
				todo = append(todo, step{k, false, false}, step{v, false, s.val})
			}
		default:
			if td := c.structs[s.tn]; td != nil {
				for _, f := range td.Fields {
					todo = append(todo, step{f.Type, s.direct, s.val})
				}
			}
		}
	}
	if c.arenaTraits == nil {
		c.arenaTraits = map[string]arenaTraits{}
	}
	c.arenaTraits[name] = t
	return t
}
