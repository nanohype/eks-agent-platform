# Contracts other repositories check

## `landing-zone-ssm.json`

The SSM parameters this repository reads and names landing-zone as publishing. landing-zone's CI checks that it publishes each one.

An SSM parameter joins two things that never reference each other. When the writer stops publishing a key, the reader gets nothing back, and every reader here treats a missing key as "not configured". So the capability turns off while everything reports healthy. `scripts/check-ssm-contract.py` checks each side that this repository holds. The keys landing-zone publishes can only be checked in landing-zone, against this list.

### How it is kept current

`scripts/check-ssm-contract.py --manifest` writes the file from the code that reads each key:
- the operator's `Config.assign` arms and `*ParamPath` builders, each under a `// ssm-producer:` line;
- the Terraform `data "aws_ssm_parameter"` reads of keys no component here writes, each under a `# ssm-producer:` line.

The `ssm contract gate` job fails a pull request in three cases:
- the committed file differs from what the code reads;
- a Terraform read of such a key names no producer;
- two readers name different producers for one key.

### Format

- `placeholders`: what each `{slot}` in a path stands for.
- `keys[].path`: the parameter's name, with its slots named.
- `keys[].shape`: the same name with every slot as `*`, one path segment per slot.
- `keys[].component`: the landing-zone component the readers' `ssm-producer` lines name. `null` means a key the readers know nothing publishes yet: `/eks-agent-platform/{cluster}/{platform}/ses/domain`, as `operators/internal/controller/platform_capability_policy.go` records.
- `keys[].readers`: the code here that reads the key, so a key that goes unpublished points at what it breaks.

### Checking it from landing-zone

1. Read the file at a fixed ref of this repository: a release tag, or `main`.
2. For each key, look for an `aws_ssm_parameter` resource in landing-zone whose name produces that shape. Each Terraform interpolation stands for one or more path segments. tenant-substrate's `${each.key}`, for example, is `${tenant}/${name}`, which produces `{platform}/{datastore}`.
3. Fail on a key with no such resource.
