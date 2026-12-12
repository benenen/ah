package cli

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/benenen/ah/internal/config"
	"github.com/spf13/cobra"
)

// foldTag maps each SimpleFold cycle to one key, matching EqualFold
// even for three-way folds like Σ, σ and ς.
func foldTag(tag string) string {
	return strings.Map(func(r rune) rune {
		for r >= utf8.RuneSelf {
			next := unicode.SimpleFold(r)
			if next <= r {
				r = next
				break
			}
			r = next
		}
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, tag)
}

// normalizeTags trims each tag and drops case-insensitive duplicates, keeping
// the first spelling, so `--tag prod,Prod` does not fail validation.
func normalizeTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	out := make([]string, 0, len(tags))
	var seen map[string]bool
	if len(tags) > 8 {
		seen = make(map[string]bool, len(tags))
	}
	for _, tag := range tags {
		tag = strings.TrimSpace(tag)
		if tag == "" {
			continue
		}
		if seen == nil {
			if (config.Connection{Tags: out}).HasTag(tag) {
				continue
			}
		} else {
			key := foldTag(tag)
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		out = append(out, tag)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// removeTags drops each named tag (case-insensitive) and reports names that
// were not present, so a typo is not mistaken for success.
func removeTags(tags, remove []string) ([]string, error) {
	remove = normalizeTags(remove)
	if len(remove) == 0 {
		return tags, nil
	}
	pending := make(map[string]bool, len(remove))
	for _, r := range remove {
		pending[foldTag(r)] = true
	}
	kept := slices.DeleteFunc(slices.Clone(tags), func(tag string) bool {
		key := foldTag(tag)
		if _, ok := pending[key]; !ok {
			return false
		}
		pending[key] = false
		return true
	})
	for _, r := range remove {
		if pending[foldTag(r)] {
			return nil, fmt.Errorf("connection has no tag %q", r)
		}
	}
	return kept, nil
}

// connectionFilter selects connections carrying every tag and containing every
// keyword (case-insensitive substring of name, host, user, note or a tag).
type connectionFilter struct {
	tags     []string
	keywords []string
}

func (f connectionFilter) names(entries map[string]config.Connection) []string {
	var names []string
	for _, name := range sortedNames(entries) {
		if f.match(name, entries[name]) {
			names = append(names, name)
		}
	}
	return names
}

func forEachHost(names []string, jobs int, run func(int, string)) {
	queue := make(chan int, len(names))
	for i := range names {
		queue <- i
	}
	close(queue)
	var workers sync.WaitGroup
	for range min(jobs, len(names)) {
		workers.Go(func() {
			for i := range queue {
				run(i, names[i])
			}
		})
	}
	workers.Wait()
}

func (f connectionFilter) match(name string, c config.Connection) bool {
	for _, tag := range f.tags {
		if !c.HasTag(tag) {
			return false
		}
	}
	fields := append([]string{name, c.Host, c.User, c.Note}, c.Tags...)
	for _, keyword := range f.keywords {
		k := strings.ToLower(keyword)
		hit := false
		for _, field := range fields {
			if strings.Contains(strings.ToLower(field), k) {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	return true
}

// completeTags offers tags already used in the configuration; `existing`
// restricts the candidates to the tags of the connection named in args[0].
func (a *app) completeTags(existing bool) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(_ *cobra.Command, args []string, partial string) ([]string, cobra.ShellCompDirective) {
		directive := cobra.ShellCompDirectiveNoFileComp
		m, err := a.connections()
		if err != nil {
			return nil, directive
		}
		seen := map[string]bool{}
		for name, c := range m {
			if existing && (len(args) == 0 || name != args[0]) {
				continue
			}
			for _, tag := range c.Tags {
				if strings.HasPrefix(strings.ToLower(tag), strings.ToLower(partial)) {
					seen[tag] = true
				}
			}
		}
		return slices.Sorted(maps.Keys(seen)), directive
	}
}
