package main

import (
	"encoding/json"
	"slices"
	"strings"
)

// reading is what a rule learned about who something grants access to. The
// document it came from goes no further: it can name accounts, buckets and
// people.
type reading struct {
	facts  []string
	severe bool // dangerous whatever the context
	public bool // admits everyone
	unsure bool
}

func (r *reading) say(severe bool, fact string) {
	if !slices.Contains(r.facts, fact) {
		r.facts = append(r.facts, fact)
	}
	r.severe = r.severe || severe
}

func (r *reading) merge(o reading) {
	for _, f := range o.facts {
		r.say(o.severe, f)
	}
	r.public = r.public || o.public
	r.unsure = r.unsure || o.unsure
}

// readPolicy reads an IAM policy document for grants that are broad enough to
// be worth a sentence. It is not a policy analyzer: it does not weigh Deny
// statements, boundaries or SCPs, and says nothing when it recognizes nothing.
func readPolicy(v any) reading {
	if v == unset {
		return reading{} // a resource policy nobody wrote grants nothing unusual
	}
	if h, ok := v.(hidden); ok {
		return reading{unsure: true, facts: []string{"the policy is " + string(h) + ", so what it grants can't be checked"}}
	}
	text := str(v)
	if strings.TrimSpace(text) == "" {
		return reading{}
	}
	var doc map[string]any
	if json.Unmarshal([]byte(text), &doc) != nil {
		return reading{unsure: true, facts: []string{"the policy is not readable JSON, so what it grants can't be checked"}}
	}

	var r reading
	for _, s := range list(doc["Statement"]) {
		stmt := asMap(s)
		if !strings.EqualFold(str(stmt["Effect"]), "Allow") {
			continue
		}
		readGrant(&r, stmt)
		readPrincipal(&r, stmt)
	}
	return r
}

// readGrant reports what a statement allows.
func readGrant(r *reading, stmt map[string]any) {
	if stmt["NotAction"] != nil {
		r.say(true, "allows every action except a named list")
	}
	everywhere := slices.Contains(list(stmt["Resource"]), any("*"))
	for _, a := range list(stmt["Action"]) {
		action := str(a)
		service, verb, _ := strings.Cut(action, ":")
		switch {
		case (action == "*" || action == "*:*") && everywhere:
			r.say(true, "allows every action on every resource")
		case action == "*" || action == "*:*":
			r.say(true, "allows every action on some resources")
		case everywhere && verb == "*":
			r.say(true, "allows "+code(token(service)+":*")+" on every resource")
		case everywhere && (strings.EqualFold(action, "iam:PassRole") || strings.EqualFold(action, "sts:AssumeRole")):
			r.say(true, "allows "+code(token(action))+" on every resource")
		}
	}
}

// readPrincipal reports who a statement trusts.
func readPrincipal(r *reading, stmt map[string]any) {
	principal := stmt["Principal"]
	switch {
	case stmt["NotPrincipal"] != nil:
		r.public = true
		r.say(true, "trusts everyone except a named list")
	case principal == "*" || slices.Contains(list(asMap(principal)["AWS"]), any("*")):
		r.public = true
		if len(asMap(stmt["Condition"])) > 0 {
			r.say(false, "trusts everyone (`*`), limited only by a condition")
		} else {
			r.say(true, "trusts everyone (`*`) with no condition")
		}
	}
	for _, f := range list(asMap(principal)["Federated"]) {
		if strings.Contains(str(f), ":oidc-provider/") {
			readOIDC(r, asMap(stmt["Condition"]))
		}
	}
}

// readOIDC checks that a web identity trust says whose token it accepts. Without
// a condition on sub, every user of a shared issuer such as GitHub's qualifies.
func readOIDC(r *reading, condition map[string]any) {
	checked := false
	for _, operands := range condition {
		for key, values := range asMap(operands) {
			if !strings.HasSuffix(strings.ToLower(key), ":sub") {
				continue
			}
			checked = true
			for _, v := range list(values) {
				// In repo:owner/name:ref a * in the last part is a branch
				// pattern. Earlier, it is somebody else's repository.
				who, _, _ := strings.Cut(strings.TrimPrefix(str(v), "repo:"), ":")
				if strings.Contains(who, "*") {
					r.say(true, "trusts an OIDC provider for a wildcard `sub`")
				}
			}
		}
	}
	if !checked {
		r.say(true, "trusts an OIDC provider without checking `sub`")
	}
}

// adminPolicies are the AWS managed policies that amount to running the account
// or the cluster.
var adminPolicies = []string{
	"AdministratorAccess", "PowerUserAccess", "IAMFullAccess", "AmazonEKSClusterAdminPolicy", "AmazonEKSAdminPolicy",
}

func readAttachment(arn any) reading {
	if arn == unset {
		return reading{}
	}
	if h, ok := arn.(hidden); ok {
		return reading{unsure: true, facts: []string{"which policy it attaches is " + string(h)}}
	}
	s := str(arn)
	if s == "" {
		return reading{}
	}
	// AWS's own policies have aws where a customer's have an account number.
	if !strings.Contains(s, "::aws:") {
		return reading{facts: []string{"attaches a customer managed policy"}}
	}
	name := s[strings.LastIndex(s, "/")+1:]
	return reading{facts: []string{"attaches " + code(token(name))}, severe: slices.Contains(adminPolicies, name)}
}

// readRBAC reads a Kubernetes role or binding, as a typed resource or a manifest.
func readRBAC(obj any) reading {
	if h, ok := obj.(hidden); ok {
		return reading{unsure: true, facts: []string{"the manifest is " + string(h)}}
	}
	var r reading
	for _, key := range []string{"rule", "rules"} {
		for _, rule := range list(at(obj, key)) {
			verbs, resources := list(at(rule, "verbs")), list(at(rule, "resources"))
			switch {
			case slices.ContainsFunc(verbs, isHidden) || slices.ContainsFunc(resources, isHidden):
				r.unsure = true
				r.say(false, "the plan does not show all of its rules")
			case slices.Contains(verbs, any("*")) && slices.Contains(resources, any("*")):
				r.say(true, "grants every verb on every resource")
			case slices.Contains(resources, any("secrets")) || slices.Contains(resources, any("*")):
				r.say(false, "grants access to secrets")
			}
		}
	}
	for _, key := range []string{"role_ref", "roleRef"} {
		switch name := at(obj, key, "name").(type) {
		case hidden:
			r.unsure = true
			r.say(false, "which role it binds is "+string(name))
		case string:
			r.say(name == "cluster-admin", "binds "+code(token(name)))
		}
	}
	if s := anonymousSubject(obj); s != "" {
		r.say(true, "applies to "+code(s))
	}
	return r
}

func anonymousSubject(obj any) string {
	for _, key := range []string{"subject", "subjects"} {
		for _, s := range list(at(obj, key)) {
			switch name := str(at(s, "name")); name {
			case "system:anonymous", "system:unauthenticated":
				return name
			}
		}
	}
	return ""
}
