package main

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strings"
)

type category int

// In the order the comment shows them.
const (
	destroys category = iota
	access
	exposure
	blind
)

// finding is one thing a reviewer has to look at. detail is written by the rules
// in this package, from fixed phrases and the few values they let through. Apart
// from names, it is the only thing that gets out of a plan.
type finding struct {
	id       string
	category category
	unit     string
	address  string
	typ      string
	action   string
	hit
}

// hit is what a rule reports before it is tied to a resource.
type hit struct {
	detail string
	unsure bool // the plan does not say; "can't tell" is a finding, not a pass
	severe bool // sorts first in its section
}

func cantTell(what string, why hidden) hit {
	return hit{detail: what + " is " + string(why), unsure: true}
}

var rules = [...]func(change) []hit{destroys: destroyHits, access: accessHits, exposure: exposureHits, blind: blindHits}

// review applies every rule to every unit and numbers what they find.
func review(units []unit) []finding {
	var out []finding
	for _, u := range units {
		for _, p := range u.problems {
			out = append(out, finding{category: blind, unit: u.name, hit: hit{detail: p, unsure: true, severe: u.broken}})
		}
		for _, c := range u.changes {
			for cat, rule := range rules {
				for _, h := range rule(c) {
					out = append(out, finding{category: category(cat), unit: c.unit, address: c.address, typ: c.typ, action: c.action, hit: h})
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.category != b.category {
			return a.category < b.category
		}
		return a.severe && !b.severe
	})
	for i := range out {
		out[i].id = fmt.Sprintf("F%d", i+1)
	}
	return out
}

func gone(c change) bool { return c.action == "delete" || c.action == "forget" }

// ── destroys ──────────────────────────────────────────────────────────────────

// holdsData matches types where a replacement loses something an apply cannot
// put back.
var holdsData = regexp.MustCompile(`^(aws_(db_instance|rds_cluster|rds_global_cluster|dynamodb_table|s3_bucket|` +
	`efs_file_system|fsx_.+|ebs_volume|elasticache_(cluster|replication_group)|memorydb_cluster|redshift_cluster|` +
	`docdb_cluster|neptune_cluster|opensearch_domain|elasticsearch_domain|msk_cluster|kinesis_stream|` +
	`cloudwatch_log_group|backup_vault|cognito_user_pool|kms_key|secretsmanager_secret)|` +
	`kubernetes_(namespace|persistent_volume|persistent_volume_claim|stateful_set)(_v1)?)$`)

func destroyHits(c change) []hit {
	var text string
	switch c.action {
	case "delete":
		text = "destroyed"
	case "replace":
		text = "destroyed and created again"
		if len(c.forced) > 0 {
			text += ", forced by " + names(c.forced)
		}
	case "forget", "forget and create":
		return []hit{{detail: "dropped from state: the real resource stays and is no longer managed"}}
	default:
		return nil
	}
	if holdsData.MatchString(c.typ) {
		return []hit{{detail: text + ". This type usually holds data or keys", severe: true}}
	}
	return []hit{{detail: text}}
}

// ── IAM and access ────────────────────────────────────────────────────────────

var accessTypes = regexp.MustCompile(`(^|_)iam_|^aws_(lambda_permission|kms_grant|eks_access_.+|eks_pod_identity_association|` +
	`ssoadmin_.+|identitystore_.+|ram_.+|organizations_policy.*|lakeformation_permissions)$|^azurerm_role_`)

// policyAttributes hold policy documents on whatever type has them.
var policyAttributes = []string{
	"assume_role_policy", "policy", "policy_document", "access_policy", "access_policies", "resource_policy", "key_policy",
}

var rbacKinds = []string{"Role", "ClusterRole", "RoleBinding", "ClusterRoleBinding", "ServiceAccount"}

// accessHits reports any change to who can do what. Every one is reported, even
// when it looks harmless, because harmless is the reviewer's call.
func accessHits(c change) []hit {
	kind := kubernetesKind(c)
	awsAuth := kind == "ConfigMap" &&
		(at(body(c, c.after), "metadata", "name") == "aws-auth" || at(body(c, c.before), "metadata", "name") == "aws-auth")
	rbac := slices.Contains(rbacKinds, kind)
	policies := changedPolicies(c)
	if !rbac && !awsAuth && !accessTypes.MatchString(c.typ) && len(policies) == 0 {
		return nil
	}

	text := c.action
	switch c.action {
	case "create":
		text = "created"
	case "update":
		text = "changed (" + names(c.changed) + ")"
	case "delete", "forget":
		return []hit{{detail: "removed"}}
	case "replace":
		text = "replaced"
	}

	var r reading
	if h, ok := c.after.(hidden); ok {
		r.unsure = true
		r.say(false, "the whole resource is "+string(h))
	}
	for _, attr := range policies {
		r.merge(readPolicy(at(c.after, attr)))
	}
	if inline := at(c.after, "inline_policy"); isHidden(inline) {
		// Every new role without inline policies looks like this, so it is
		// mentioned without marking the whole role as unreadable.
		r.say(false, "the plan does not list its inline policies, if it has any")
	} else {
		for _, p := range list(inline) {
			r.merge(readPolicy(at(p, "policy")))
		}
	}
	for _, attr := range []string{"policy_arn", "managed_policy_arns"} {
		for _, arn := range list(at(c.after, attr)) {
			r.merge(readAttachment(arn))
		}
	}
	if rbac {
		r.merge(readRBAC(body(c, c.after)))
	}
	if awsAuth {
		r.say(false, "maps AWS identities to cluster users")
	}
	if len(r.facts) > 0 {
		text += ": " + strings.Join(r.facts, "; ")
	}
	return []hit{{detail: text, severe: r.severe, unsure: r.unsure}}
}

// changedPolicies names the policy attributes this change sets or alters.
func changedPolicies(c change) []string {
	if strings.Contains(c.typ, "lifecycle") || strings.Contains(c.typ, "autoscaling") {
		return nil // about retention and scaling, not access
	}
	var out []string
	for _, attr := range policyAttributes {
		before, after := at(c.before, attr), at(c.after, attr)
		if (before == nil || before == "") && (after == nil || after == "" || after == unset) {
			continue
		}
		if c.action != "update" || slices.Contains(c.changed, attr) {
			out = append(out, attr)
		}
	}
	return out
}

// ── public exposure ───────────────────────────────────────────────────────────

func exposureHits(c change) []hit {
	if gone(c) {
		// Removing a guard exposes something. Removing anything else does not.
		if c.typ == "aws_s3_bucket_public_access_block" || c.typ == "aws_s3_account_public_access_block" {
			return []hit{{detail: "the S3 public access block is removed", severe: true}}
		}
		return nil
	}
	old := exposed(c, c.before)
	hits := exposed(c, c.after)
	for i, h := range hits {
		// Still worth saying, but not something this change did.
		if !h.unsure && slices.Contains(old, h) {
			hits[i].detail += " (already so before this change)"
			hits[i].severe = false
		}
	}
	return hits
}

// exposed reports how state v of a resource can be reached from outside.
func exposed(c change, v any) []hit {
	if v == nil {
		return nil
	}
	var out []hit
	add := func(h ...hit) { out = append(out, h...) }

	// flag reports a boolean attribute that exposes something when it equals bad.
	flag := func(value any, bad bool, what, text string) {
		switch value := value.(type) {
		case hidden:
			add(cantTell(what, value))
		case bool:
			if value == bad {
				add(hit{detail: text, severe: true})
			}
		}
	}

	if h, ok := v.(hidden); ok {
		return []hit{cantTell("the whole resource", h)}
	}

	// These names mean the same thing on every type that has them.
	flag(at(v, "publicly_accessible"), true, "whether it is publicly accessible", "publicly accessible")
	flag(at(v, "associate_public_ip_address"), true, "whether it gets a public IP address", "gets a public IP address")

	switch c.typ {
	case "aws_security_group", "aws_default_security_group", "aws_network_acl", "aws_default_network_acl":
		if h, ok := at(v, "ingress").(hidden); ok {
			add(cantTell("the inline ingress list", h))
			break
		}
		for _, r := range list(at(v, "ingress")) {
			if at(r, "action") != "deny" {
				add(ingressHits(r)...)
			}
		}
	case "aws_security_group_rule":
		if at(v, "type") != "egress" {
			add(ingressHits(v)...)
		}
	case "aws_vpc_security_group_ingress_rule":
		add(ingressHits(v)...)
	case "aws_network_acl_rule":
		if at(v, "egress") != true && at(v, "rule_action") != "deny" {
			add(ingressHits(v)...)
		}

	case "aws_s3_bucket_public_access_block", "aws_s3_account_public_access_block":
		var off []string
		for _, attr := range []string{"block_public_acls", "block_public_policy", "ignore_public_acls", "restrict_public_buckets"} {
			switch value := at(v, attr).(type) {
			case hidden:
				add(cantTell("`"+attr+"`", value))
			case bool:
				if !value {
					off = append(off, attr)
				}
			default: // unset, which AWS reads as off
				off = append(off, attr)
			}
		}
		if len(off) > 0 {
			add(hit{detail: "S3 public access is not fully blocked: " + names(off) + " off", severe: true})
		}
	case "aws_s3_bucket", "aws_s3_bucket_acl", "aws_s3_object":
		switch acl := at(v, "acl").(type) {
		case hidden:
			if acl != unset { // unset is private
				add(cantTell("the ACL", acl))
			}
		case string:
			if strings.HasPrefix(acl, "public-") || acl == "authenticated-read" {
				add(hit{detail: "the ACL is " + code(token(acl)), severe: true})
			}
		}
		for _, g := range list(at(v, "access_control_policy", "grant")) {
			_, group, _ := strings.Cut(str(at(g, "grantee", "uri")), "/groups/global/")
			if group == "AllUsers" || group == "AuthenticatedUsers" {
				add(hit{detail: "the ACL grants access to " + code(group), severe: true})
			}
		}

	case "aws_lb", "aws_alb", "aws_elb":
		internal := at(v, "internal")
		if internal == unset {
			internal = false // what AWS does when nobody says
		}
		flag(internal, false, "whether the load balancer is internal", "an internet-facing load balancer")
	case "aws_eks_cluster":
		add(eksHit(at(v, "vpc_config"))...)
	case "aws_opensearch_domain", "aws_elasticsearch_domain":
		if len(list(at(v, "vpc_options"))) == 0 {
			add(hit{detail: "its endpoint is outside any VPC, so only the access policy protects it"})
		}
	case "aws_ecs_service":
		flag(at(v, "network_configuration", "assign_public_ip"), true, "whether tasks get a public IP address", "tasks get public IP addresses")
	case "aws_launch_template":
		for _, n := range list(at(v, "network_interfaces")) {
			// A string in the provider's schema, not a bool.
			if at(n, "associate_public_ip_address") == "true" {
				add(hit{detail: "instances get a public IP address", severe: true})
			}
		}
	case "aws_subnet":
		flag(at(v, "map_public_ip_on_launch"), true, "whether instances get a public IP address", "everything launched here gets a public IP address")
	case "aws_lambda_function_url":
		if at(v, "authorization_type") == "NONE" {
			add(hit{detail: "a function URL with no authentication", severe: true})
		}
	case "aws_lambda_permission":
		if at(v, "principal") == "*" {
			add(hit{detail: "everyone (`*`) can invoke the function", severe: true})
		}
	case "aws_ami_launch_permission":
		if at(v, "group") == "all" {
			add(hit{detail: "the image is shared with every AWS account", severe: true})
		}
	case "aws_db_snapshot", "aws_db_cluster_snapshot":
		if slices.Contains(list(at(v, "shared_accounts")), any("all")) {
			add(hit{detail: "the snapshot is shared with every AWS account", severe: true})
		}
	case "aws_cloudfront_distribution", "aws_apigatewayv2_api", "aws_globalaccelerator_accelerator":
		add(hit{detail: "public by design"})
	}

	// A role's trust policy is an IAM question, answered in that section.
	if !strings.HasPrefix(c.typ, "aws_iam_") && strings.HasPrefix(c.typ, "aws_") {
		for _, attr := range policyAttributes {
			if r := readPolicy(at(v, attr)); r.public {
				add(hit{detail: "its resource policy admits everyone (`*`)", severe: r.severe})
			}
		}
	}
	add(kubernetesExposure(c, v)...)
	return out
}

// ingressHits reads one ingress rule in any of the shapes the provider has.
func ingressHits(rule any) []hit {
	if h, ok := rule.(hidden); ok {
		return []hit{cantTell("an ingress rule", h)}
	}
	var out []hit
	for _, attr := range []string{"cidr_blocks", "ipv6_cidr_blocks", "cidr_ipv4", "cidr_ipv6", "cidr_block", "ipv6_cidr_block"} {
		for _, source := range list(at(rule, attr)) {
			if h, ok := source.(hidden); ok {
				out = append(out, cantTell("who is allowed in on "+ports(rule), h))
			} else if prefix, open := wideOpen(str(source)); open {
				out = append(out, hit{detail: "allows ingress from " + code(prefix) + " on " + ports(rule), severe: true})
			}
		}
	}
	for _, attr := range []string{"prefix_list_ids", "prefix_list_id"} {
		if l := list(at(rule, attr)); len(l) > 0 && l[0] != "" {
			out = append(out, hit{detail: "allows ingress from a prefix list on " + ports(rule) + ", and the plan does not show who is in it", unsure: true})
		}
	}
	return out
}

// wideOpen reports whether a CIDR is the internet, or so much of it that the
// difference does not matter: 0.0.0.0/0 is sometimes written as two /1s.
func wideOpen(cidr string) (string, bool) {
	p, err := netip.ParsePrefix(cidr)
	if err != nil {
		return "", false
	}
	widest := 8
	if p.Addr().Is6() {
		widest = 16
	}
	return p.String(), p.Bits() < widest && !p.Addr().IsPrivate()
}

func ports(rule any) string {
	proto := at(rule, "protocol")
	if proto == nil {
		proto = at(rule, "ip_protocol")
	}
	from, to := at(rule, "from_port"), at(rule, "to_port")
	switch {
	case isHidden(proto) || isHidden(from) || isHidden(to):
		return "ports the plan does not show"
	case proto == "-1" || proto == "all":
		return "every port"
	case from == nil || to == nil:
		return "protocol " + token(fmt.Sprint(proto))
	case from == to:
		return token(fmt.Sprintf("%v/%v", proto, from))
	default:
		return token(fmt.Sprintf("%v/%v-%v", proto, from, to))
	}
}

func eksHit(vpc any) []hit {
	switch public := at(vpc, "endpoint_public_access").(type) {
	case hidden:
		return []hit{cantTell("whether the cluster API endpoint is public", public)}
	case bool:
		if !public {
			return nil
		}
	}
	// Public to everyone is the default, so missing values land here too.
	cidrs := list(at(vpc, "public_access_cidrs"))
	if len(cidrs) == 0 || cidrs[0] == unset {
		return []hit{{detail: "the cluster API endpoint is public and open to every address", severe: true}}
	}
	for _, cidr := range cidrs {
		if h, ok := cidr.(hidden); ok {
			return []hit{{detail: "the cluster API endpoint is public, and who can reach it is " + string(h), unsure: true, severe: true}}
		}
		if prefix, open := wideOpen(str(cidr)); open {
			return []hit{{detail: "the cluster API endpoint is public and open to " + code(prefix), severe: true}}
		}
	}
	return []hit{{detail: fmt.Sprintf("the cluster API endpoint is public, limited to %d address range(s)", len(cidrs))}}
}

func kubernetesExposure(c change, v any) []hit {
	obj := body(c, v)
	annotation := func(key string) any { return at(obj, "metadata", "annotations", key) }

	switch kubernetesKind(c) {
	case "Service":
		kind := at(obj, "spec", "type")
		if h, ok := kind.(hidden); ok {
			return []hit{cantTell("the service type", h)}
		}
		if kind == "NodePort" {
			return []hit{{detail: "a NodePort service, open on every node"}}
		}
		if kind != "LoadBalancer" {
			return nil
		}
		scheme := annotation("service.beta.kubernetes.io/aws-load-balancer-scheme")
		legacy := annotation("service.beta.kubernetes.io/aws-load-balancer-internal")
		switch {
		case isHidden(scheme) || isHidden(legacy):
			return []hit{{detail: "a LoadBalancer service, and the plan does not show whether it is internal", unsure: true}}
		case scheme == "internal" || legacy == "true":
			return []hit{{detail: "a LoadBalancer service, annotated as internal"}}
		}
		return []hit{{detail: "a LoadBalancer service with no internal annotation", severe: true}}
	case "Ingress":
		switch annotation("alb.ingress.kubernetes.io/scheme") {
		case "internet-facing":
			return []hit{{detail: "an internet-facing Ingress", severe: true}}
		case "internal":
			return nil
		}
		return []hit{{detail: "an Ingress, and whether it is public depends on its controller", unsure: true}}
	case "Gateway":
		return []hit{{detail: "a Gateway, and whether it is public depends on its controller", unsure: true}}
	case "RoleBinding", "ClusterRoleBinding":
		if s := anonymousSubject(obj); s != "" {
			return []hit{{detail: "grants access to " + code(s) + ", which is anyone who can reach the API", severe: true}}
		}
	}
	return nil
}

// kubernetesKind names the object a Kubernetes resource manages, whether it is a
// typed resource or a raw manifest.
func kubernetesKind(c change) string {
	name, ok := strings.CutPrefix(c.typ, "kubernetes_")
	if !ok {
		return ""
	}
	if name == "manifest" {
		if kind := str(at(c.after, "manifest", "kind")); kind != "" {
			return kind
		}
		return str(at(c.before, "manifest", "kind"))
	}
	if i := strings.LastIndex(name, "_v"); i > 0 {
		name = name[:i]
	}
	var kind strings.Builder
	for part := range strings.SplitSeq(name, "_") {
		if part != "" {
			kind.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
	}
	return kind.String()
}

// body is the Kubernetes object inside a resource.
func body(c change, v any) any {
	if c.typ == "kubernetes_manifest" {
		return at(v, "manifest")
	}
	return v
}

// ── what the plan cannot show ─────────────────────────────────────────────────

// opaque types hand a bundle to something else, which decides what to create.
var opaque = map[string]string{
	"helm_release":                 "a Helm chart, and these rules do not read what it creates",
	"kubectl_manifest":             "a raw manifest, and these rules do not read it",
	"aws_cloudformation_stack":     "a CloudFormation stack, and the plan does not list what it creates",
	"aws_cloudformation_stack_set": "a CloudFormation stack set, and the plan does not list what it creates",
}

func blindHits(c change) []hit {
	switch c.action {
	case "delete", "forget":
		return nil
	case "create", "update", "replace", "forget and create":
	default:
		return []hit{{detail: "an action these rules do not recognize", unsure: true, severe: true}}
	}
	if text, ok := opaque[c.typ]; ok {
		return []hit{{detail: text, unsure: true}}
	}
	if c.typ == "kubernetes_manifest" && kubernetesKind(c) == "" {
		return []hit{{detail: "a manifest whose kind the plan does not show", unsure: true}}
	}
	return nil
}

// covered reports whether the IAM and exposure rules know a type's provider.
func covered(typ string) bool {
	_, isOpaque := opaque[typ]
	return isOpaque || strings.HasPrefix(typ, "aws_") || strings.HasPrefix(typ, "kubernetes_")
}

// names lists attribute names, which come from a provider's schema.
func names(attrs []string) string {
	const most = 6
	var quoted []string
	for i, a := range attrs {
		if i == most {
			quoted = append(quoted, fmt.Sprintf("%d more", len(attrs)-most))
			break
		}
		quoted = append(quoted, code(token(a)))
	}
	return strings.Join(quoted, ", ")
}
