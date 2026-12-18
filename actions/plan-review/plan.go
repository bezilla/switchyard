package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

// planFileName is the name searched for when an input is a directory.
const planFileName = "plan.json"

// planFile is the part of `show -json` this action reads. Variables, outputs,
// prior state and provider configuration are not fields here, so they are never
// decoded, let alone sent.
//
// Configuration is read for one question: did the author set this attribute, or
// is it unknown because the provider will fill it in? Only the attribute names
// are looked at.
type planFile struct {
	FormatVersion   string           `json:"format_version"`
	Errored         bool             `json:"errored"`
	Complete        *bool            `json:"complete"`
	ResourceChanges []resourceChange `json:"resource_changes"`
	DeferredChanges []struct {
		ResourceChange resourceChange `json:"resource_change"`
	} `json:"deferred_changes"`
	Configuration struct {
		RootModule configModule `json:"root_module"`
	} `json:"configuration"`
}

type configModule struct {
	Resources []struct {
		Address     string         `json:"address"`
		Expressions map[string]any `json:"expressions"`
	} `json:"resources"`
	ModuleCalls map[string]struct {
		Module configModule `json:"module"`
	} `json:"module_calls"`
}

var instanceKey = regexp.MustCompile(`\[(?:"(?:[^"\\]|\\.)*"|[0-9]+)\]`)

// expressions returns the attributes a resource's author set, or nil if the plan
// does not have its configuration.
func (m configModule) expressions(address string) any {
	address = instanceKey.ReplaceAllString(address, "")
	for {
		rest, ok := strings.CutPrefix(address, "module.")
		if !ok {
			break
		}
		name, inner, _ := strings.Cut(rest, ".")
		m, address = m.ModuleCalls[name].Module, inner
	}
	for _, r := range m.Resources {
		if r.Address != address {
			continue
		}
		if r.Expressions == nil { // left out when nothing is set
			return map[string]any{}
		}
		return r.Expressions
	}
	return nil
}

type resourceChange struct {
	Address string `json:"address"`
	Mode    string `json:"mode"`
	Type    string `json:"type"`
	Change  struct {
		Actions         []string `json:"actions"`
		Before          any      `json:"before"`
		After           any      `json:"after"`
		AfterUnknown    any      `json:"after_unknown"`
		BeforeSensitive any      `json:"before_sensitive"`
		AfterSensitive  any      `json:"after_sensitive"`
		ReplacePaths    [][]any  `json:"replace_paths"`
	} `json:"change"`
}

// hidden stands in for a value the plan does not show. Rules see it instead of
// the value, so a rule cannot read something sensitive by accident, and cannot
// mistake "not known yet" for "not set".
type hidden string

const (
	unknown   hidden = "not known until apply"
	sensitive hidden = "marked sensitive"
	// unset is unknown because nobody set it, so the provider or the cloud will
	// pick. A rule that knows the default can use it. Dynamic blocks also look
	// like this, because the plan leaves them out of the configuration.
	unset hidden = "not set directly and not known until apply"
)

// change is one resource change with everything hidden already removed.
type change struct {
	unit    string
	address string
	typ     string
	action  string // create, update, delete, replace, forget, or whatever the plan said
	before  any
	after   any
	changed []string // top-level attribute names, for updates and replacements
	forced  []string // top-level attribute names that forced a replacement
}

// unit is one plan file.
type unit struct {
	name     string
	changes  []change
	problems []string // reasons this plan does not show everything
	broken   bool     // the file could not be read as a plan at all
}

// findPlans resolves the input lines to files. Each line is a file, a glob, or a
// directory to search for plan.json.
func findPlans(lines string) ([]string, error) {
	var files []string
	for line := range strings.Lines(lines) {
		pattern := strings.TrimSpace(line)
		if pattern == "" {
			continue
		}
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return nil, fmt.Errorf("plans: bad pattern %q: %w", pattern, err)
		}
		// A pattern that matches nothing is an error, not an empty review. "No
		// risks found" because the path was wrong is the worst thing this
		// could say.
		if len(matches) == 0 {
			return nil, fmt.Errorf("plans: nothing matches %q", pattern)
		}
		for _, m := range matches {
			found, err := plansUnder(m)
			if err != nil {
				return nil, err
			}
			files = append(files, found...)
		}
	}
	slices.Sort(files)
	files = slices.Compact(files)
	if len(files) == 0 {
		return nil, errors.New("plans: no plan files found")
	}
	return files, nil
}

func plansUnder(path string) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return []string{path}, nil
	}
	var files []string
	err = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && d.Name() == ".terraform": // provider binaries
			return filepath.SkipDir
		case !d.IsDir() && d.Name() == planFileName:
			files = append(files, p)
		}
		return nil
	})
	return files, err
}

// unitName turns a path into something a reviewer recognizes. Terragrunt writes
// to .terragrunt-stack/<unit>/.terragrunt-cache/<hash>/<hash>/.../plan.json, and
// only <unit> means anything.
func unitName(path string) string {
	p := filepath.ToSlash(path)
	if _, after, ok := strings.Cut(p, ".terragrunt-stack/"); ok {
		p = after
	}
	if before, _, ok := strings.Cut(p, "/.terragrunt-cache/"); ok {
		return before
	}
	p = strings.TrimSuffix(p, "/"+planFileName)
	return strings.TrimSuffix(p, ".json")
}

// unitNames names every file, without the directories they all share.
func unitNames(files []string) []string {
	split := make([][]string, len(files))
	for i, f := range files {
		split[i] = strings.Split(unitName(f), "/")
	}
	shared := 0
	for len(files) > 1 {
		for _, parts := range split {
			if shared == len(parts)-1 || parts[shared] != split[0][shared] {
				goto done
			}
		}
		shared++
	}
done:
	out := make([]string, len(files))
	for i, parts := range split {
		out[i] = strings.Join(parts[shared:], "/")
	}
	return out
}

func readUnit(name, path string) unit {
	u := unit{name: name}
	raw, err := os.ReadFile(path) //nolint:gosec // the path is the action's input
	if err != nil {
		u.broken, u.problems = true, []string{"the plan file could not be read, so nothing in it was checked"}
		return u
	}
	var p planFile
	// The decoder's error can quote the plan, so it is not repeated.
	if err := json.Unmarshal(raw, &p); err != nil || p.FormatVersion == "" {
		u.broken, u.problems = true, []string{"the file is not the output of `show -json`, so nothing in it was checked"}
		return u
	}
	if p.Errored {
		u.problems = append(u.problems, "planning stopped on an error, so changes may be missing")
	} else if p.Complete != nil && !*p.Complete {
		u.problems = append(u.problems, "the plan is partial, and more changes will follow it")
	}
	for _, d := range p.DeferredChanges {
		u.problems = append(u.problems, code(d.ResourceChange.Address)+" was deferred and is not planned yet")
	}
	for _, rc := range p.ResourceChanges {
		action := actionName(rc.Change.Actions)
		if action == "no-op" || action == "read" || rc.Mode == "data" {
			continue
		}
		u.changes = append(u.changes, newChange(u.name, action, rc, p.Configuration.RootModule.expressions(rc.Address)))
	}
	return u
}

func actionName(actions []string) string {
	switch s := strings.Join(actions, ","); s {
	case "delete,create", "create,delete":
		return "replace"
	case "create,forget":
		// The old object is left behind, which the forget rule describes.
		return "forget and create"
	case "":
		return "unknown"
	default:
		return s
	}
}

func newChange(unitName, action string, rc resourceChange, set any) change {
	c := change{
		unit:    unitName,
		address: rc.Address,
		typ:     rc.Type,
		action:  action,
		before:  overlay(rc.Change.Before, rc.Change.BeforeSensitive, nil),
		after:   markUnset(overlay(rc.Change.After, rc.Change.AfterSensitive, rc.Change.AfterUnknown), set),
	}
	if rc.Change.Before == nil || rc.Change.After == nil {
		return c
	}
	for _, path := range rc.Change.ReplacePaths {
		if len(path) > 0 {
			c.forced = append(c.forced, str(path[0]))
		}
	}
	slices.Sort(c.forced)
	c.forced = slices.Compact(c.forced)

	// Compared before redaction, so a changed password still counts as a change.
	// Only the attribute's name is kept.
	before, after := asMap(rc.Change.Before), asMap(rc.Change.After)
	pending := asMap(rc.Change.AfterUnknown)
	names := map[string]bool{}
	for _, attrs := range []map[string]any{before, after, pending} {
		for k := range attrs {
			names[k] = hasTrue(pending[k]) || !reflect.DeepEqual(before[k], after[k])
		}
	}
	for k, differs := range names {
		if differs {
			c.changed = append(c.changed, k)
		}
	}
	slices.Sort(c.changed)
	return c
}

// overlay replaces every sensitive or unknown part of v with a hidden marker.
// sens and unk have the shape the plan format gives them: true for a whole
// value, or a map or list that mirrors it.
func overlay(v, sens, unk any) any {
	if sens == true {
		return sensitive
	}
	if unk == true {
		return unknown
	}
	if v == nil && !hasTrue(unk) {
		return nil
	}

	vm, isMap := v.(map[string]any)
	um, unkMap := unk.(map[string]any)
	if isMap || v == nil && unkMap {
		sm := asMap(sens)
		out := make(map[string]any, len(vm))
		for k := range vm {
			out[k] = overlay(vm[k], sm[k], um[k])
		}
		for k := range um {
			out[k] = overlay(vm[k], sm[k], um[k])
		}
		return out
	}

	vl, isList := v.([]any)
	ul, unkList := unk.([]any)
	if isList || v == nil && unkList {
		sl, _ := sens.([]any)
		out := make([]any, max(len(vl), len(ul)))
		for i := range out {
			out[i] = overlay(index(vl, i), index(sl, i), index(ul, i))
		}
		return out
	}
	return v
}

// markUnset turns unknown into unset wherever set, the author's configuration,
// does not mention the attribute.
func markUnset(v, set any) any {
	attrs, ok := v.(map[string]any)
	if !ok || set == nil {
		return v
	}
	for k, value := range attrs {
		switch value := value.(type) {
		case hidden:
			if value == unknown && asMap(set)[k] == nil {
				attrs[k] = unset
			}
		case []any: // nested blocks, configured as a list in the same order
			blocks, _ := asMap(set)[k].([]any)
			for i := range value {
				value[i] = markUnset(value[i], index(blocks, i))
			}
		}
	}
	return attrs
}

func index(l []any, i int) any {
	if i < len(l) {
		return l[i]
	}
	return nil
}

func hasTrue(v any) bool {
	switch v := v.(type) {
	case bool:
		return v
	case map[string]any:
		for _, e := range v {
			if hasTrue(e) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, hasTrue)
	}
	return false
}

// at walks down v by attribute name. A nested block is a list of one in most
// provider schemas and a plain object in a Kubernetes manifest; both read the
// same here. A hidden value anywhere on the way is the answer.
func at(v any, path ...string) any {
	for _, key := range path {
		if l, ok := v.([]any); ok {
			v = index(l, 0)
		}
		if h, ok := v.(hidden); ok {
			return h
		}
		v = asMap(v)[key]
	}
	return v
}

// list reads v as a list. A lone value becomes a list of one, which is also how
// IAM policies abbreviate.
func list(v any) []any {
	switch v := v.(type) {
	case nil:
		return nil
	case []any:
		return v
	default:
		return []any{v}
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func isHidden(v any) bool {
	_, ok := v.(hidden)
	return ok
}
