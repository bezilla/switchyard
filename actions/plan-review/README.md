# Plan review

A GitHub Action that comments on a pull request with what is risky in an OpenTofu or
Terraform plan: destroys, IAM changes and public exposure first, then an explanation
in plain English.

**Fixed rules find the risks. The model only explains them.** The lists at the top of
the comment are computed in code and are there whatever the model says, or if there is
no model at all.

It is advisory. It is not a gate, and it does not replace reading the plan.

## Try it

From the repository root, with Go and python3:

```sh
make plan-review
```

This builds a gateway, puts a stub behind it in place of a model, and runs the action
on the [fixture plans](testdata/stack) as dry runs. Then it does the same with only
simulated providers, a wrong key and a spent budget. No account, no cost.

## Use it

```yaml
on: pull_request

permissions:
  contents: read
  pull-requests: write

jobs:
  plan:
    runs-on: ubuntu-latest
    steps:
      # ... check out, then plan with -out=tofuplan ...
      - run: tofu show -json tofuplan > plan.json
      - uses: bezilla/switchyard/actions/plan-review@<full commit SHA>
        with:
          plans: plan.json
          name: staging
          endpoint: ${{ vars.SWITCHYARD_URL }}
          api-key: ${{ secrets.SWITCHYARD_API_KEY }}
```

Run it in the job that made the plan. Plan JSON holds secrets in the clear, and on a
public repository anyone with a GitHub account can download a workflow artifact.

Use `pull_request`, never `pull_request_target`. A fork's pull request then gets no
secrets and a read-only token, so skip the step there.

| input | default | |
|---|---|---|
| `plans` | required | one file, glob or directory per line; directories are searched for `plan.json` |
| `name` | `plan` | what was planned; each name gets its own comment |
| `endpoint` | | base URL of the gateway |
| `api-key` | | gateway key; without it or `endpoint` there are findings and no explanation |
| `max-tokens` | `600` | cap on the explanation |
| `timeout-seconds` | `60` | how long to wait for the gateway, retry included |
| `require-explanation` | `false` | fail the job, after commenting, when there is no explanation |
| `dry-run` | `false` | write to the step summary instead of the pull request |
| `comment-file` | | also write the comment to this file |
| `pull-request` | from the event | |
| `github-token` | the job's token | needs `pull-requests: write` |

### The gateway

- Give the action [its own key](../../docs/cost-controls.md#keys-and-teams) and a
  budget that rejects, and turn `require_key` on.
- The runner has to reach it. Nothing protects a gateway's `/admin` endpoints, so do
  not put one on the internet as it is. Put a TLS proxy in front that passes only
  `POST /v1/chat/completions`, or use a runner inside the network.
- The key is sent over plain `http` only to `localhost`, a private IP address, or an
  in-cluster name ending in `.svc` or `.svc.cluster.local`. Anything else is refused.

## What leaves the runner

Two places get data: the gateway, along with whichever provider it routes to, and the
pull request.

| sent to the gateway | |
|---|---|
| resource addresses, types and actions | addresses include `for_each` keys |
| unit names | from the path of each plan file |
| names of changed top-level attributes | never their values |
| the rules' sentences | exactly the text in the comment's lists |

Those sentences can contain: CIDR ranges that are open to the world, ports and
protocols, canned ACL names, the names of AWS managed policies, an IAM action that is
granted on everything, and the name of a bound Kubernetes role.

Nothing else is sent. Attribute values, policy documents, tags, variables, outputs,
prior state and provider configuration stay on the runner, whether or not they are
marked sensitive. A value marked sensitive is hidden from the rules too, so they report
that they can't tell. The comment holds the lists and the model's text. The job log
holds counts and, if there is no explanation, the reason.

An address is sent as it is. If a `for_each` key is confidential, so is the address.

## What the rules look for

- **Destroys**: deletes, replacements and what forced them, and resources dropped from
  state. Types that usually hold data sort first.
- **IAM and access**: every change to an IAM resource, a resource policy, an EKS access
  entry or Kubernetes RBAC. Wildcard grants, admin policies, trust in everyone, and OIDC
  trust that does not check `sub` are called out.
- **Public exposure**: ingress from anywhere, S3 public access, public databases,
  internet-facing load balancers, public EKS endpoints, public IPs, open function URLs,
  shared images and snapshots, and Kubernetes services, ingresses and gateways.
- **Not visible in the plan**: Helm charts and CloudFormation stacks, deferred changes,
  and plans that stopped on an error.

Something unknown until apply is reported as **can't tell**, not passed over.

## When there is no explanation

The comment still has the findings, says why the rest is missing, and the job passes
unless `require-explanation` is set. That covers a gateway that is down, slow, over
budget or refusing the key, and an answer that is empty or malformed.

It also covers **simulated providers**. Switchyard always has `apex`, `bargain` and
`local`, and falls back to them with a 200 and random words when every real provider is
down. The action reads `X-Switchyard-Provider` and never shows their text.

A plan file that cannot be read is reported in the comment, and then fails the job. So
does a `plans` line that matches nothing.

## Untrusted text

Whoever opens a pull request chooses the names in its plan, so those names can try to
talk to the model or to GitHub.

- The model gets the plan as one line of JSON inside a random delimiter, and is told it
  is data. That makes injection harder, not impossible.
- So the model's text is never trusted. It is length-capped and quoted below the lists,
  with HTML, links, images, mentions and issue references made inert.
- If the text skips a finding, cites one that does not exist, or reads like an
  all-clear, the comment says so above it. The all-clear check is a list of phrases and
  can miss one. The other two do not depend on wording.

## Limitations

- The rules know AWS and Kubernetes. Other providers get the destroy check only, and the
  comment names the types.
- They read a plan, not an account. They do not see drift, a security group attached
  elsewhere, SCPs, or whether a subnet has a route to the internet.
- Policy reading looks for broad grants. It does not weigh `Deny` statements, conditions
  or boundaries.
- The comment is limited to 60,000 bytes. Long lists are cut, with a count of what was
  left out.
- A pull request from the same repository can edit the workflow that runs this.

## How it is built

Go, standard library only, compiled on the runner from the commit you pin. It is in the
same module as the gateway, so the same tests, linter and vulnerability scan cover it,
and there is no bundle or binary in git to take on trust. The price is a Go setup and a
build of a few seconds per job.

The comment is found by a marker on its first line, and edited only if the token's own
identity wrote it.
