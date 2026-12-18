package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func load(t *testing.T, path string) []unit {
	t.Helper()
	files, err := findPlans(path)
	if err != nil {
		t.Fatal(err)
	}
	var units []unit
	for i, name := range unitNames(files) {
		units = append(units, readUnit(name, files[i]))
	}
	return units
}

func TestFindingsInFixtureStack(t *testing.T) {
	var got []string
	for _, f := range review(load(t, "testdata/stack")) {
		unsure := ""
		if f.unsure {
			unsure = "?"
		}
		got = append(got, f.id+unsure+" "+sections[f.category].heading+" "+f.unit+" "+f.address)
	}
	want := []string{
		"F1 Destroys and replacements database aws_db_instance.orders",
		"F2 Destroys and replacements network aws_s3_bucket_public_access_block.assets",
		"F3 IAM and access platform aws_iam_role.deploy",
		"F4 IAM and access platform aws_iam_role_policy_attachment.deploy",
		"F5 IAM and access platform kubernetes_cluster_role_binding_v1.ops",
		"F6 Public exposure database aws_db_instance.orders",
		`F7 Public exposure network aws_security_group_rule.admin["ssh"]`,
		"F8 Public exposure network aws_s3_bucket_public_access_block.assets",
		"F9 Public exposure platform module.web.kubernetes_service_v1.web",
		"F10? Public exposure network aws_vpc_security_group_ingress_rule.partner",
		"F11 Public exposure network aws_lb.web",
		"F12? Not visible in the plan platform helm_release.ingress",
	}
	if !slices.Equal(got, want) {
		t.Errorf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// object parses a JSON literal, so a case reads like the plan it stands for.
func object(t *testing.T, s string) any {
	t.Helper()
	if s == "" {
		return nil
	}
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	return v
}

func TestRules(t *testing.T) {
	const open = `"cidr_blocks":["0.0.0.0/0"],"protocol":"tcp","from_port":22,"to_port":22`
	for _, tc := range []struct {
		name, typ, action   string
		before, after       string
		unknown, sens       string
		config              string
		category            category
		want                string // substring of the one finding in category, or "" for none
		wantUnsure, notable bool
	}{
		{name: "replace", typ: "aws_instance", action: "delete,create", before: `{}`, after: `{}`, category: destroys, want: "created again"},
		{name: "create before destroy", typ: "aws_instance", action: "create,delete", before: `{}`, after: `{}`, category: destroys, want: "created again"},
		{name: "delete of a data store", typ: "aws_s3_bucket", action: "delete", before: `{}`, category: destroys, want: "holds data", notable: true},
		{name: "forget", typ: "aws_s3_bucket", action: "forget", before: `{}`, category: destroys, want: "no longer managed"},
		{name: "update destroys nothing", typ: "aws_s3_bucket", action: "update", before: `{}`, after: `{}`, category: destroys},
		{name: "action from the future", typ: "aws_instance", action: "explode", before: `{}`, after: `{}`, category: blind, want: "do not recognize", wantUnsure: true, notable: true},

		{name: "inline security group", typ: "aws_security_group", action: "create", after: `{"ingress":[{` + open + `}]}`, category: exposure, want: "`0.0.0.0/0` on tcp/22", notable: true},
		{name: "ipv6", typ: "aws_security_group", action: "create", after: `{"ingress":[{"ipv6_cidr_blocks":["::/0"],"protocol":"-1"}]}`, category: exposure, want: "`::/0` on every port", notable: true},
		{name: "half the internet", typ: "aws_vpc_security_group_ingress_rule", action: "create", after: `{"cidr_ipv4":"128.0.0.0/1","ip_protocol":"-1"}`, category: exposure, want: "128.0.0.0/1", notable: true},
		{name: "private range", typ: "aws_vpc_security_group_ingress_rule", action: "create", after: `{"cidr_ipv4":"10.0.0.0/8"}`, category: exposure},
		{name: "egress", typ: "aws_security_group_rule", action: "create", after: `{"type":"egress",` + open + `}`, category: exposure},
		{name: "source not known yet", typ: "aws_security_group_rule", action: "create", after: `{"type":"ingress"}`, unknown: `{"cidr_blocks":true}`, category: exposure, want: "not known until apply", wantUnsure: true},
		{name: "one source not known yet", typ: "aws_security_group_rule", action: "create", after: `{"type":"ingress","cidr_blocks":["10.0.0.0/8",null]}`, unknown: `{"cidr_blocks":[false,true]}`, category: exposure, want: "not known until apply", wantUnsure: true},
		{name: "sensitive source", typ: "aws_security_group_rule", action: "create", after: `{"type":"ingress",` + open + `}`, sens: `{"cidr_blocks":true}`, category: exposure, want: "marked sensitive", wantUnsure: true},
		{name: "prefix list", typ: "aws_security_group_rule", action: "create", after: `{"type":"ingress","prefix_list_ids":["pl-1"]}`, category: exposure, want: "prefix list", wantUnsure: true},
		{name: "open before and after", typ: "aws_security_group_rule", action: "update", before: `{` + open + `}`, after: `{` + open + `,"description":"x"}`, category: exposure, want: "already so"},

		{name: "public database", typ: "aws_rds_cluster_instance", action: "create", after: `{"publicly_accessible":true}`, category: exposure, want: "publicly accessible", notable: true},
		{name: "public database not known yet", typ: "aws_db_instance", action: "create", after: `{}`, unknown: `{"publicly_accessible":true}`, category: exposure, want: "not known", wantUnsure: true},
		{name: "bucket ACL", typ: "aws_s3_bucket_acl", action: "create", after: `{"acl":"public-read"}`, category: exposure, want: "public-read", notable: true},
		{name: "public access block half off", typ: "aws_s3_bucket_public_access_block", action: "create", after: `{"block_public_acls":true,"block_public_policy":false,"ignore_public_acls":true,"restrict_public_buckets":true}`, category: exposure, want: "`block_public_policy` off", notable: true},
		{name: "bucket policy for everyone", typ: "aws_s3_bucket_policy", action: "create", after: `{"policy":"{\"Statement\":{\"Effect\":\"Allow\",\"Principal\":\"*\",\"Action\":\"s3:GetObject\",\"Resource\":\"x\"}}"}`, category: exposure, want: "admits everyone", notable: true},
		{name: "internal load balancer", typ: "aws_lb", action: "create", after: `{"internal":true}`, category: exposure},
		{name: "load balancer left to the default", typ: "aws_lb", action: "create", after: `{}`, unknown: `{"internal":true}`, config: `{}`, category: exposure, want: "internet-facing", notable: true},
		{name: "load balancer set from something unknown", typ: "aws_lb", action: "create", after: `{}`, unknown: `{"internal":true}`, config: `{"internal":{"references":["x"]}}`, category: exposure, want: "not known until apply", wantUnsure: true},
		{name: "cluster endpoint by default", typ: "aws_eks_cluster", action: "create", after: `{"vpc_config":[{"endpoint_public_access":true}]}`, category: exposure, want: "every address", notable: true},
		{name: "cluster endpoint limited", typ: "aws_eks_cluster", action: "create", after: `{"vpc_config":[{"endpoint_public_access":true,"public_access_cidrs":["203.0.113.0/24"]}]}`, category: exposure, want: "limited to 1"},
		{name: "cluster endpoint private", typ: "aws_eks_cluster", action: "create", after: `{"vpc_config":[{"endpoint_public_access":false}]}`, category: exposure},
		{name: "function URL", typ: "aws_lambda_function_url", action: "create", after: `{"authorization_type":"NONE"}`, category: exposure, want: "no authentication", notable: true},

		{name: "service", typ: "kubernetes_service", action: "create", after: `{"spec":[{"type":"LoadBalancer"}]}`, category: exposure, want: "LoadBalancer", notable: true},
		{name: "cluster service", typ: "kubernetes_service", action: "create", after: `{"spec":[{"type":"ClusterIP"}]}`, category: exposure},
		{name: "internal service manifest", typ: "kubernetes_manifest", action: "create", after: `{"manifest":{"kind":"Service","metadata":{"annotations":{"service.beta.kubernetes.io/aws-load-balancer-scheme":"internal"}},"spec":{"type":"LoadBalancer"}}}`, category: exposure, want: "annotated as internal"},
		{name: "ingress", typ: "kubernetes_ingress_v1", action: "create", after: `{"metadata":[{}]}`, category: exposure, want: "depends on its controller", wantUnsure: true},
		{name: "manifest not known yet", typ: "kubernetes_manifest", action: "create", after: `{}`, unknown: `{"manifest":true}`, category: blind, want: "does not show", wantUnsure: true},

		{name: "admin policy", typ: "aws_iam_policy", action: "create", after: `{"policy":"{\"Statement\":[{\"Effect\":\"Allow\",\"Action\":\"*\",\"Resource\":\"*\"}]}"}`, category: access, want: "every action on every resource", notable: true},
		{name: "deny is not a grant", typ: "aws_iam_policy", action: "create", after: `{"policy":"{\"Statement\":[{\"Effect\":\"Deny\",\"Action\":\"*\",\"Resource\":\"*\"}]}"}`, category: access, want: "created"},
		{name: "policy not known yet", typ: "aws_iam_policy", action: "create", after: `{}`, unknown: `{"policy":true}`, category: access, want: "can't be checked", wantUnsure: true},
		{name: "policy that is not JSON", typ: "aws_iam_policy", action: "create", after: `{"policy":"oops"}`, category: access, want: "can't be checked", wantUnsure: true},
		{name: "customer policy attached", typ: "aws_iam_role_policy_attachment", action: "create", after: `{"policy_arn":"arn:aws:iam::123456789012:policy/internal-name"}`, category: access, want: "attaches a customer managed policy"},
		{name: "wildcard OIDC subject", typ: "aws_iam_role", action: "create", after: `{"assume_role_policy":"{\"Statement\":[{\"Effect\":\"Allow\",\"Principal\":{\"Federated\":\"arn:aws:iam::123456789012:oidc-provider/x\"},\"Condition\":{\"StringLike\":{\"x:sub\":\"repo:example/*:ref\"}}}]}"}`, category: access, want: "wildcard", notable: true},
		{name: "removed policy", typ: "aws_iam_role_policy", action: "delete", before: `{"policy":"{}"}`, category: access, want: "removed"},
		{name: "key policy", typ: "aws_kms_key", action: "update", before: `{"policy":"{}"}`, after: `{"policy":"{\"a\":1}"}`, category: access, want: "changed (`policy`)"},
		{name: "scaling policy is not access", typ: "aws_autoscaling_policy", action: "create", after: `{"policy":"x"}`, category: access},
		{name: "cluster role", typ: "kubernetes_cluster_role_v1", action: "create", after: `{"rule":[{"verbs":["*"],"resources":["*"]}]}`, category: access, want: "every verb", notable: true},
		{name: "anonymous binding", typ: "kubernetes_manifest", action: "create", after: `{"manifest":{"kind":"ClusterRoleBinding","roleRef":{"name":"view"},"subjects":[{"name":"system:anonymous"}]}}`, category: access, want: "system:anonymous", notable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rc resourceChange
			rc.Address, rc.Type = tc.typ+".x", tc.typ
			rc.Change.Before, rc.Change.After = object(t, tc.before), object(t, tc.after)
			rc.Change.AfterUnknown, rc.Change.AfterSensitive = object(t, tc.unknown), object(t, tc.sens)
			c := newChange("u", actionName(strings.Split(tc.action, ",")), rc, object(t, tc.config))

			var got []finding
			for _, f := range review([]unit{{name: "u", changes: []change{c}}}) {
				if f.category == tc.category {
					got = append(got, f)
				}
			}
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("want nothing, got %+v", got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("want one finding, got %+v", got)
			}
			if f := got[0]; !strings.Contains(f.detail, tc.want) || f.unsure != tc.wantUnsure || f.severe != tc.notable {
				t.Errorf("got %+v, want %q with unsure=%v severe=%v", f.hit, tc.want, tc.wantUnsure, tc.notable)
			}
		})
	}
}

func TestExpressionsFollowModules(t *testing.T) {
	var p planFile
	err := json.Unmarshal([]byte(`{"configuration":{"root_module":{"module_calls":{"net":{"module":{"resources":[
		{"address":"aws_lb.x","expressions":{"internal":{}}},{"address":"aws_kms_key.k"}]}}}}}}`), &p)
	if err != nil {
		t.Fatal(err)
	}
	root := p.Configuration.RootModule
	if got := asMap(root.expressions(`module.net["a.b]"].aws_lb.x[0]`)); got["internal"] == nil {
		t.Error("did not find a resource behind instance keys")
	}
	if got := root.expressions("module.net.aws_kms_key.k"); got == nil {
		t.Error("a resource that sets nothing looks like one with no configuration")
	}
	if got := root.expressions("aws_lb.other"); got != nil {
		t.Errorf("unknown resource: got %v, want nil", got)
	}
}

func TestProblemsWithThePlanAreFindings(t *testing.T) {
	for name, body := range map[string]string{
		"errored":  `{"format_version":"1.2","errored":true}`,
		"partial":  `{"format_version":"1.2","complete":false}`,
		"deferred": `{"format_version":"1.2","deferred_changes":[{"resource_change":{"address":"aws_lb.x"}}]}`,
		"not JSON": `FAKE-SENSITIVE`,
		"a state":  `{"version":4}`,
	} {
		path := filepath.Join(t.TempDir(), "plan.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		f := review([]unit{readUnit("u", path)})
		if len(f) != 1 || f[0].category != blind || !f[0].unsure || strings.Contains(f[0].detail, "FAKE") {
			t.Errorf("%s: got %+v", name, f)
		}
	}
}

func TestFindPlans(t *testing.T) {
	if _, err := findPlans("testdata/nothing-here"); err == nil {
		t.Error("a path that matches nothing must be an error, not an empty review")
	}
	if _, err := findPlans(t.TempDir()); err == nil {
		t.Error("a directory with no plans must be an error, not an empty review")
	}
	got, err := findPlans("testdata/*.json\ntestdata/stack\n\ntestdata/quiet.json\n")
	if err != nil || len(got) != 6 {
		t.Errorf("got %v, %v; want six files with no duplicates", got, err)
	}
}

func TestUnitNames(t *testing.T) {
	got := unitNames([]string{
		"live/staging/.terragrunt-stack/eks/.terragrunt-cache/aB/cD/modules/eks/plan.json",
		"live/staging/.terragrunt-stack/vpc/.terragrunt-cache/eF/gH/modules/vpc/plan.json",
	})
	if !slices.Equal(got, []string{"eks", "vpc"}) {
		t.Errorf("terragrunt: got %v", got)
	}
	if got := unitNames([]string{"out/a/plan.json", "out/b.json"}); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("plain: got %v", got)
	}
}
