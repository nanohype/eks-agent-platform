# Contracts other repositories check

## `landing-zone-ssm.json`

The SSM parameters this repository reads and names landing-zone as publishing. landing-zone's CI checks that it publishes each one.

An SSM parameter joins two things that never reference each other. When landing-zone stops publishing one of these keys, nothing in landing-zone notices. What breaks depends on the reader:
- A Terraform read fails the plan of the component that reads it.
- The operator refuses to reconcile without its four required keys (`operators/internal/operatorconfig/arrival.go`).
- The operator reads every other key as "not configured". The capability it carries turns off while everything reports healthy, which is the case this list exists for.

`scripts/check-ssm-contract.py` checks each side this repository holds. The keys landing-zone publishes can only be checked in landing-zone, against this list.

### How it is kept current

`scripts/check-ssm-contract.py --manifest` writes the file from the code that reads each key:
- the operator's `Config.assign` arms and `*ParamPath` builders, each under a `// ssm-producer:` claim;
- the Terraform `data "aws_ssm_parameter"` reads of keys no component here writes, each under a `# ssm-producer:` claim.

A claim opens with the repository that publishes the key and, where there is one, the component: `ssm-producer: landing-zone's agent-iam component, ...`.

The `ssm contract gate` job fails a pull request when the list could be wrong in any of these ways:
- the committed file is not what the readers make;
- the operator reads SSM outside the body of a function the gate knows as a reader, so a key could be read without reaching the list;
- a known reader is handed a key the gate cannot resolve: a caller passes one built some way other than a `*ParamPath` builder or a `Config.assign` arm's const, a reader's list names a key no arm decodes, or the reader is taken as a value;
- a Terraform read of a key no component here writes makes no claim;
- a claim does not open that way, or names a repository other than landing-zone;
- a path has a slot no placeholder names;
- two readers name different landing-zone components for one key.

It also fails on this repository's own side of each key, such as a parameter written here that nothing reads. What a reader does with a key inside its own body is its reviewer's to read. `scripts/check-ssm-contract.py` describes every case.

### Format

- **`placeholders`:** what each `{slot}` in a path stands for.
- **`keys[].path`:** the parameter's name, with its slots named.
- **`keys[].shape`:** the same name with each slot as `*`.
- **`keys[].component`:** the landing-zone component the readers' claims name.
  - It is `null` where a claim names landing-zone but no component.
  - Today that is one key, `/eks-agent-platform/{cluster}/{platform}/ses/domain`, whose claim (`operators/internal/controller/platform_capability_policy.go`) records that nothing publishes it yet.
- **`keys[].readers`:** the code here that reads the key, so an unpublished key points at what it breaks.

### Checking it from landing-zone

1. Read the file at a pinned commit or release tag of this repository, and move the pin in a pull request of its own. Reading `main` would let a change here alter landing-zone's CI result with no change in landing-zone to review.
2. For each key with a component, find an `aws_ssm_parameter` resource in that component whose name renders to the key's path, with each slot standing only for the value its placeholder names:
   - `{cluster}` is the cluster name that component deploys for, and nothing else;
   - `{platform}` and `{datastore}` are the tenant and datastore names its `for_each` iterates.

   One interpolation may stand for several slots. tenant-substrate's `${each.key}` is `${tenant}/${name}`, which renders `{platform}/{datastore}`.
3. Fail on a key no resource renders, and on an interpolation the check cannot resolve to what it stands for.
4. Report a key whose component is `null` as unassigned, without failing on it. No landing-zone component has taken it on, so there is nothing to hold to the list yet. When a component does, its claim here names it and step 2 holds it.
