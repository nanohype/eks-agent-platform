################################################################################
# The account's cost pipeline — ONE of it, not one per environment.
#
# A Cost and Usage Report covers the whole account, and nothing in it names a cluster
# or a workload environment. A CUR 2.0 export CAN be filtered — its query statement
# takes a WHERE clause — but there is no column to filter ON that would carve out one
# environment's share. So a per-environment pipeline is not a view of that environment:
# it is another complete copy of the same billing data, in another bucket, catalogued
# into another Glue database, queried through another Athena workgroup. Every copy
# correct, every copy the whole account, which is why the duplication never shows up as
# a broken query. It costs a bill and a maintenance surface instead.
#
# One layer down the same shape stops being merely wasteful. The Bedrock invocation
# log group is an account+region singleton (bedrock-account owns it), and a log group
# accepts five subscription filters — so per-environment cost publishers all attach
# cleanly, and each processes every record into the account-global `agents/Bedrock`
# namespace that the budget reconciler reads with Stat=Sum. N copies means N times the
# real number, from N green applies. An apply that failed would be kinder.
#
# So this component is applied once, from live/org/, and everything per-cluster
# lives in cost-access: the operator's IAM grant, and the republished handles under
# the cluster prefix the operator actually sweeps.
#
# It owns the QUERY LAYER — the Glue catalog, the CUR table over landing-zone's
# export, the Athena workgroup, the reconciliation view, and the invocation-cost
# publisher with its estimates. The export itself belongs to landing-zone, for the
# reason described below.
################################################################################

data "aws_caller_identity" "current" {}
data "aws_partition" "current" {}
data "aws_region" "current" {}

################################################################################
# The account's Cost and Usage Report belongs to landing-zone, not here.
#
# A CUR covers the whole account and carries no column that would narrow it to one,
# which makes it substrate rather than application, so it lives in landing-zone's
# org-cost with the rest of the account's billing configuration. This component builds
# the query layer over it and owns none of it.
#
# It is a CUR 2.0 Data Export specifically, and that is not a version preference.
# A Bedrock model invocation is not a taggable resource, so no `resourceTags/`
# column is ever populated on one — a query filtering a resource tag returns no
# rows, successfully, forever. AWS attributes that spend by the calling identity
# instead, and IAM principal fields exist only in CUR 2.0.
#
# Read over SSM rather than a terragrunt `dependency`: a dependency across roots
# resolves at parse time, so a per-root leaf would fail `init` rather than
# `apply` whenever landing-zone's state was absent.
################################################################################

# ssm-producer: landing-zone's org-cost component.
data "aws_ssm_parameter" "cur_export_bucket" {
  name = "/platform/org/cost/cur-export-bucket"
}

# ssm-producer: landing-zone's org-cost component.
data "aws_ssm_parameter" "cur_export_prefix" {
  name = "/platform/org/cost/cur-export-prefix"
}

# ssm-producer: landing-zone's org-cost component.
data "aws_ssm_parameter" "cur_export_name" {
  name = "/platform/org/cost/cur-export-name"
}

locals {
  # Account + region. Region is load-bearing even though a CUR's DATA is
  # account-global: these are S3 buckets and a Glue database, which live in a region
  # and share a global namespace, so a second region must not collide on the name.
  prefix = "${var.environment}-${data.aws_caller_identity.current.account_id}-${data.aws_region.current.region}-cost"

  tags = merge(var.tags, {
    Component = "cost-pipeline"
    Tier      = "platform"
    Scope     = "account"

    # Stamped on this component's own resources to make the key OBSERVABLE, which is
    # what starts AWS's clock toward being able to activate it. The pipeline's own
    # storage genuinely belongs to the account rather than to any tenant, so `org` is
    # the honest value and not a placeholder.
    #
    # Without this nothing in a fresh account ever carries the key, AWS never lists
    # it, and the activation below can never happen — the tenants that would carry it
    # do not exist until the platform does.
    PlatformId = "org"
  })

  # Teardown posture. There is no environment token to branch on here — this
  # component is applied once for the account, so `development` is not a thing it
  # can be. The lever is the explicit one only.
  #
  # All three buckets need it. access-logs takes writes from the first PUT; estimates
  # and athena-results are versioned, so their lifecycle rules write delete markers that
  # are themselves current versions and an expiry alone never empties them.
  bucket_force_destroy = var.force_destroy_buckets

  # Where landing-zone's export actually lands. A CUR 2.0 Data Export writes under
  # <prefix>/<export name>/, so the CUR table's location needs all three parts — and a
  # wrong one does not fail: the table is created over a location holding no objects,
  # and every query against it returns zero rows and exits zero.
  #
  # nonsensitive() because the SSM data source marks every value sensitive regardless of
  # type, and that mark would propagate into the table's location and its projection
  # template, printing both as (sensitive value) in every plan — hiding which bucket the
  # account's cost table is about to be pointed at.
  cur_export_bucket   = nonsensitive(data.aws_ssm_parameter.cur_export_bucket.value)
  cur_export_prefix   = nonsensitive(data.aws_ssm_parameter.cur_export_prefix.value)
  cur_export_name     = nonsensitive(data.aws_ssm_parameter.cur_export_name.value)
  cur_export_location = "s3://${local.cur_export_bucket}/${local.cur_export_prefix}/${local.cur_export_name}/"
  cur_export_arn      = "arn:${data.aws_partition.current.partition}:s3:::${local.cur_export_bucket}"

  # The IAM path prefix for the cost publisher's tag-read grant, normalized the same way the
  # operator normalizes it before creating a role (platform_iam.go and platform_session_iam.go
  # both append a missing trailing slash). The path is used as a PREFIX on both sides, so
  # without the same normalization here a value of "/eks-agent-platform/tenants" yields the
  # grant `role/eks-agent-platform/tenants*` while the operator creates roles under
  # `/eks-agent-platform/tenants/` — a grant that matches nothing, every lookup AccessDenied,
  # every invocation attributed to "unknown", every budget reading low.
  #
  # It arrives as a variable rather than from agent-iam's SSM contract because agent-iam
  # publishes the path per CLUSTER and this component is applied once for the account,
  # so there is no single cluster subtree it could read. The value is an account-wide
  # constant in landing-zone (agent-iam's local.tenant_role_path), which is why one
  # variable can stand for every cluster.
  #
  # It is not left as an unchecked mirror. This component publishes the path it used,
  # and every cluster's cost-access reads BOTH that and its own agent-iam parameter
  # and refuses to create the operator grant if they disagree — so the constant is
  # verified once per cluster, at the layer that can see both values, instead of
  # being asserted by a comment here.
  tenant_iam_path = endswith(var.tenant_iam_path, "/") ? var.tenant_iam_path : "${var.tenant_iam_path}/"

  # nonsensitive() because the aws_ssm_parameter data source marks every value
  # sensitive regardless of type, and that mark would propagate into the Lambda
  # permission's source_arn and the subscription filter — printing them as
  # (sensitive value) in every plan and hiding which log group the account's cost
  # publisher is about to attach itself to.
  bedrock_invocation_log_group = nonsensitive(data.aws_ssm_parameter.bedrock_invocation_log_group.value)

  # How a CUR 2.0 line item names its platform.
  #
  # The column is `resource_tags`, and its keys carry a `user_` prefix. Both of those
  # are read out of the export, not out of the dictionary — see
  # cur-export-schema.txt, which records the delivered columns and the observed key
  # shape (`user_project`, `user_business_unit`, `user_cost_center`). A tag key
  # appears there only once it has been activated as a cost-allocation tag.
  #
  # This previously read `element_at(tags, 'resourceTags/PlatformId')`, which was
  # wrong three ways at once: no `tags` column exists, no `resourceTags/` prefix
  # exists, and the second COALESCE branch named an `iamPrincipal/` prefix that
  # appears nowhere in the delivered data either. Athena resolves Parquet by name
  # with parquet.column.index.access=false, so all three resolved to NULL instead of
  # failing, and every line item attributed to a NULL platform. The tests passed
  # throughout, because they asserted the query said what the table said.
  #
  # element_at(), not resource_tags['...']. Athena is Trino, where the map subscript
  # operator RAISES on a missing key rather than returning NULL — so an untagged
  # line item would fail the entire query instead of yielding a row.
  cur_platform_tag_expr = "element_at(resource_tags, 'user_PlatformId')"

  # Bedrock spend this export CAN identify.
  #
  # Only the AmazonBedrock product code. Anthropic models bill through AWS
  # Marketplace under opaque per-product codes (7zgyu5r4uonlsrnaq20qq63eo is one,
  # observed in this account's data), and the only handle that names them is the
  # `product` map — which this export does not deliver. That is recorded in
  # cur-export-schema.txt under [absent], not left as a surprise.
  #
  # THE CONSEQUENCE IS REAL AND IS NOT PAPERED OVER: this filter sees the
  # AmazonBedrock-coded share of model spend and nothing else. A prior live
  # measurement put that at $0.01 of $0.78. Recovering the rest requires an export
  # carrying the product map, which means recreating the export — a CUR export's
  # table configuration cannot be altered after creation. Until then the
  # reconciliation view is honest about a narrow slice rather than confidently wrong
  # about all of it, and reconciliation_scope below says so in the view's own output.
  cur_bedrock_filter = "line_item_product_code = 'AmazonBedrock'"
}

################################################################################
# Access-logs bucket — receives server-access logs from the estimates and Athena
# results buckets so audit access stays separable from the data path.
################################################################################

resource "aws_s3_bucket" "access_logs" {
  bucket = "${local.prefix}-access-logs-${data.aws_caller_identity.current.account_id}"

  # Takes writes from the first PUT the CUR and Athena buckets make.
  force_destroy = local.bucket_force_destroy

  tags = local.tags
}

resource "aws_s3_bucket_public_access_block" "access_logs" {
  bucket                  = aws_s3_bucket.access_logs.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_server_side_encryption_configuration" "access_logs" {
  bucket = aws_s3_bucket.access_logs.id
  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

resource "aws_s3_bucket_lifecycle_configuration" "access_logs" {
  bucket = aws_s3_bucket.access_logs.id
  rule {
    id     = "expire-access-logs"
    status = "Enabled"
    filter {}
    expiration {
      days = var.access_logs_retention_days
    }
  }
}

resource "aws_s3_bucket_policy" "access_logs" {
  bucket = aws_s3_bucket.access_logs.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "AllowLogDelivery"
      Effect    = "Allow"
      Principal = { Service = "logging.s3.amazonaws.com" }
      Action    = "s3:PutObject"
      Resource  = "${aws_s3_bucket.access_logs.arn}/*"
      Condition = {
        StringEquals = { "aws:SourceAccount" = data.aws_caller_identity.current.account_id }
      }
    }]
  })
}

################################################################################
# Estimates bucket
#
# Holds one thing: the per-(platform, model, day) NDJSON records the
# invocation-cost publisher writes under `estimates/`, which the Glue table further
# down reads through partition projection. The account's billing detail is not here
# — landing-zone owns the CUR 2.0 export and its bucket, and this component only
# queries it.
#
# So the objects in this bucket are first-party output with exactly one writer, and
# that is what decides its encryption below.
################################################################################

resource "aws_s3_bucket" "estimates" {
  bucket = "${local.prefix}-estimates-${data.aws_caller_identity.current.account_id}"

  # Versioned, so an expiry alone cannot empty it — delete markers are current versions.
  force_destroy = local.bucket_force_destroy

  tags = local.tags
}

resource "aws_s3_bucket_logging" "estimates" {
  bucket        = aws_s3_bucket.estimates.id
  target_bucket = aws_s3_bucket.access_logs.id
  target_prefix = "estimates/"
}

resource "aws_s3_bucket_versioning" "estimates" {
  bucket = aws_s3_bucket.estimates.id
  versioning_configuration {
    status = "Enabled"
  }
}

# The account cost key, same as the results bucket and the workgroup.
#
# No AWS service delivers into this bucket, so nothing here has to tolerate a service
# principal that cannot use a CMK. The only writer is the publisher Lambda, which sets
# ServerSideEncryption=aws:kms and SSEKMSKeyId per object and holds GenerateDataKey on
# exactly this key — so the default governs nothing on the live path and everything on
# any other path, which is what a default is for. Leaving it at SSE-S3 would mean an
# object written by anything but the Lambda is weaker than the object beside it.
#
# bucket_key_enabled because every object here is small and written on a per-batch
# cadence; a data key per object would bill a KMS request per put.
resource "aws_s3_bucket_server_side_encryption_configuration" "estimates" {
  bucket = aws_s3_bucket.estimates.id
  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm     = "aws:kms"
      kms_master_key_id = var.data_kms_key_arn
    }
    bucket_key_enabled = true
  }
}

resource "aws_s3_bucket_public_access_block" "estimates" {
  bucket                  = aws_s3_bucket.estimates.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}


# Estimate retention — the invocation-cost-publisher writes small NDJSON objects under
# estimates/ on every log batch; bound their accumulation so the Athena scan stays
# cheap. Prefix-scoped rather than bucket-wide so anything later written outside the
# publisher's prefix keeps whatever retention it is given.
#
# The projected partition range starts before this retention does, deliberately. The
# range advertises every day back to the projection start while the rule empties days
# older than estimate_retention_days, so a query walks locations that hold nothing —
# which Athena skips at no charge. Narrowing the range to track the retention would
# make it a function of plantimestamp() and put the table into a perpetual diff.
resource "aws_s3_bucket_lifecycle_configuration" "estimates" {
  bucket = aws_s3_bucket.estimates.id

  rule {
    id     = "expire-estimates"
    status = "Enabled"
    filter {
      prefix = "${local.estimate_prefix}/"
    }
    expiration {
      days = var.estimate_retention_days
    }
    noncurrent_version_expiration {
      noncurrent_days = 1
    }
  }

  rule {
    id     = "drop-expired-delete-markers"
    status = "Enabled"
    filter {}

    # Same bookkeeping problem as athena-results: on a versioned bucket an expiry writes a
    # delete marker rather than removing the object, and the marker is a current version.
    expiration {
      expired_object_delete_marker = true
    }
  }
}


################################################################################
# Athena workgroup + database
################################################################################

resource "aws_s3_bucket" "athena_results" {
  bucket = "${local.prefix}-athena-${data.aws_caller_identity.current.account_id}"

  # Versioned, and every reconciler tick writes a result object here.
  force_destroy = local.bucket_force_destroy

  tags = local.tags
}

resource "aws_s3_bucket_logging" "athena_results" {
  bucket        = aws_s3_bucket.athena_results.id
  target_bucket = aws_s3_bucket.access_logs.id
  target_prefix = "athena-results/"
}

resource "aws_s3_bucket_versioning" "athena_results" {
  bucket = aws_s3_bucket.athena_results.id
  versioning_configuration {
    status = "Enabled"
  }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "athena_results" {
  bucket = aws_s3_bucket.athena_results.id
  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm     = "aws:kms"
      kms_master_key_id = var.data_kms_key_arn
    }
    bucket_key_enabled = true
  }
}

resource "aws_s3_bucket_public_access_block" "athena_results" {
  bucket                  = aws_s3_bucket.athena_results.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_lifecycle_configuration" "athena_results" {
  bucket = aws_s3_bucket.athena_results.id

  rule {
    id     = "expire-results"
    status = "Enabled"
    filter {}

    expiration {
      days = var.athena_results_retention_days
    }

    # The bucket is versioned, so the expiry above does not delete anything — it writes a
    # delete marker, which is itself the object's new current version. Without these two the
    # bucket only ever grows, and both the storage bill and a teardown outlive the retention
    # the rule appears to set.
    noncurrent_version_expiration {
      noncurrent_days = 1
    }
  }

  rule {
    id     = "drop-expired-delete-markers"
    status = "Enabled"
    filter {}

    # A delete marker with no versions left under it is pure bookkeeping that still counts as
    # an object. S3 rejects days/date in the same expiration block as this flag, so it is its
    # own rule.
    expiration {
      expired_object_delete_marker = true
    }
  }

  rule {
    id     = "abort-incomplete-result-uploads"
    status = "Enabled"
    filter {}

    # A result set large enough is written as a multipart upload, and the reconciler stops a
    # query that outruns its poll window — so an aborted or timed-out write leaves parts
    # behind. Orphaned parts are billed and are invisible to both the expiry rules above and
    # to a ListObjects, because they are not objects yet. Without this the bucket carries a
    # cost nothing in the console accounts for and a teardown wedges on it.
    abort_incomplete_multipart_upload {
      days_after_initiation = 7
    }
  }
}

resource "aws_athena_workgroup" "cost" {
  name = local.prefix
  tags = local.tags

  configuration {
    enforce_workgroup_configuration    = true
    publish_cloudwatch_metrics_enabled = true

    result_configuration {
      output_location = "s3://${aws_s3_bucket.athena_results.id}/results/"

      encryption_configuration {
        encryption_option = "SSE_KMS"
        kms_key_arn       = var.data_kms_key_arn
      }
    }
  }
}

resource "aws_glue_catalog_database" "cost" {
  name = replace(local.prefix, "-", "_")
  tags = local.tags
}

################################################################################
# The operator's grant is NOT here.
#
# It attaches to one cluster's operator role, discovered from that cluster's
# agent-iam SSM contract — a per-cluster act, and this component is applied once for
# the account. N clusters need N policies and N attachments, so they live in
# cost-access, which is applied per cluster and reads this component's published
# handles.
#
# The same is true of the Athena workgroup a cluster's operator runs in. A workgroup
# decides the output location and encryption for every caller in it, and enforces
# them — so one workgroup for the account is one results prefix shared by every
# cluster, with no way for a caller to vary it. That is one-per-caller-set, the same
# cardinality as the grant, so it lives in cost-access too. The workgroup that stays
# here is the account's own query surface, which the reconciliation named query binds
# to.
#
# What stays here is what there is one of: the buckets, the catalog, the account
# workgroup and the publisher.
################################################################################

################################################################################
# The CUR table — declared, not discovered.
#
# The operator's Budget reconciler issues `SUM(line_item_unblended_cost) FROM
# <database>.<table>` against this table on every tick. It reads the table's name
# from SSM, so the name published there has to be the name of a table that exists.
#
# ── Why there is no crawler ────────────────────────────────────────────────
#
# A Glue crawler names the tables it creates itself, and AWS does not document the
# rule. `add-crawler.html` says only "The crawler generates the names for the tables
# that it creates" and "The name of the table is based on the Amazon S3 prefix or
# folder name", plus character and length constraints. Every worked example in the
# Glue docs points the same way — last path segment, character-normalized
# (`s3://.../sentiment-results` → `sentiment_results`) — but that is an inference
# from examples, not a contract. AWS itself calls it "the catalog table naming
# algorithm" and lists, verbatim, as a reason to bypass it: "You want to choose the
# catalog table name and not rely on the catalog table naming algorithm."
#
# So a crawler over this export produces a table named for whichever folder it
# settles on, and any name this component computes for the operator to query is a
# prediction of an undocumented algorithm. A prediction that misses does not fail
# the apply — the table simply is not there under that name, every budget query
# comes back FAILED, and reconcileBudget records that as UNREADABLE SPEND and
# returns before the kill-switch block. Budgets hold their last value and a tenant
# over its cap is never stopped, with nothing red anywhere.
#
# Declaring the table removes the prediction: the name below is the name the
# operator gets, because it is the same string.
#
# The alternative — declare the table and point a crawler at it as a catalog target
# so it keeps the schema fresh — was rejected. A crawler that rewrites a declared
# table's columns puts Terraform and the crawler in a fight over the same field,
# which is only settled with `ignore_changes` on the column set; and a column set
# Terraform declares but never enforces is one a test can assert without the assert
# meaning anything after the first apply.
#
# ── Why partitions are projected, not registered ───────────────────────────
#
# Data Exports partitions by billing period: `.../data/BILLING_PERIOD=YYYY-MM/`. A
# crawler registers those partitions when it runs, which means that at the start of
# each billing period the new partition does not exist in the catalog until the next
# crawl. The reconciler's query is month-to-date with no partition predicate, so in
# that window it matches no rows and `COALESCE(SUM(...), 0)` returns 0 — every
# tenant reads $0 spend, every budget reads healthy, and the kill switch cannot
# fire. It looks identical to a quiet month.
#
# Partition projection has no registration step. Athena computes the partition
# locations from the range at query time, so a billing period is queryable the
# moment its first object lands.
#
# Reading the export needs no role here. Athena runs S3 under the CALLER's identity,
# and the caller is a cluster's operator, whose grant on the export bucket is in
# cost-access.
################################################################################

locals {
  # The Glue table name is OURS, deliberately not derived from the export name.
  #
  # The location is contract — it is composed from all three values landing-zone
  # publishes, because that is where the data actually is. The name is not: it is a
  # Data Catalog identity this component owns, and binding it to the export's name
  # would mean a rename in landing-zone silently repointing every operator at a
  # table that does not exist yet.
  cur_table_name = "cur"

  # AWS delivers `<prefix>/<export-name>/data/BILLING_PERIOD=YYYY-MM/` with a SIBLING
  # `<prefix>/<export-name>/metadata/` holding the manifest JSON. The table location
  # is the `data` folder specifically — AWS's own procedure for this export says to
  # point at "the s3://<bucket-name>/<prefix>/<export-name>/data folder". A location
  # one level up covers the JSON manifests too, which are neither Parquet nor this
  # schema.
  cur_data_location = "${local.cur_export_location}data/"

  # First billing period that can hold data. The export cannot deliver a partition
  # older than itself, and projection over a range that starts before the first
  # delivery costs nothing — Athena skips locations with no objects.
  cur_projection_start = "2025-01"

  estimate_prefix     = "estimates"
  estimate_table_name = "invocation_cost_estimates"
  reconciliation_view = "invocation_cost_reconciliation"
}

resource "aws_glue_catalog_table" "cur" {
  database_name = aws_glue_catalog_database.cost.name
  name          = local.cur_table_name
  table_type    = "EXTERNAL_TABLE"

  parameters = {
    classification = "parquet"

    # `BILLING_PERIOD` is upper-case in the S3 key and `billing_period` as a column,
    # so the location template spells the key out rather than relying on Hive-style
    # inference from the partition column's name.
    "projection.enabled"                      = "true"
    "projection.billing_period.type"          = "date"
    "projection.billing_period.format"        = "yyyy-MM"
    "projection.billing_period.range"         = "${local.cur_projection_start},NOW"
    "projection.billing_period.interval"      = "1"
    "projection.billing_period.interval.unit" = "MONTHS"
    "storage.location.template"               = "${local.cur_data_location}BILLING_PERIOD=$${billing_period}"
  }

  storage_descriptor {
    location      = local.cur_data_location
    input_format  = "org.apache.hadoop.hive.ql.io.parquet.MapredParquetInputFormat"
    output_format = "org.apache.hadoop.hive.ql.io.parquet.MapredParquetOutputFormat"

    ser_de_info {
      serialization_library = "org.apache.hadoop.hive.ql.io.parquet.serde.ParquetHiveSerDe"

      # Load-bearing, and stated rather than left to the default.
      #
      # The export delivers the ten columns recorded in cur-export-schema.txt; the
      # columns below are the ones this org queries. That subset is only legal
      # because Athena resolves Parquet
      # columns by NAME: "Athena reads Parquet by name by default, as defined in
      # SERDEPROPERTIES ( 'parquet.column.index.access'='false' )". Reading by name
      # is also what lets AWS add columns to CUR without this table changing.
      #
      # Flipped to "true", every column below would resolve by ORDINAL instead —
      # `line_item_unblended_cost` would read whatever the first column in the file
      # happens to be, and the query would succeed and return a number that is not
      # spend. Silent and wrong beats loud and wrong here, so it is pinned.
      parameters = {
        "parquet.column.index.access" = "false"
      }
    }

    # Exactly the columns this org's two CUR queries reference: the operator's
    # month-to-date budget query (budget_reconcile.go) and the reconciliation view
    # below. Every one is present in cur-export-schema.txt, which is read from the
    # live export rather than from the AWS dictionary.
    #
    # Both directions matter and they fail differently. A column referenced by a
    # query and missing HERE fails the query outright, and a failed query is
    # unreadable spend — loud. A column declared here and missing from the EXPORT
    # resolves to NULL for every row, because parquet.column.index.access=false
    # makes Athena match by name and shrug at an absent one — silent, and how a
    # NULL-attributed reconciliation view passed every gate. tests/budget_path.tftest.hcl
    # holds this set against both the queries and the recorded export.
    columns {
      name = "line_item_unblended_cost"
      type = "double"
    }
    columns {
      name = "line_item_usage_start_date"
      type = "timestamp"
    }
    columns {
      name = "line_item_line_item_type"
      type = "string"
    }
    columns {
      name = "line_item_product_code"
      type = "string"
    }
    columns {
      name = "line_item_usage_account_id"
      type = "string"
    }
    # Queried with element_at() rather than the subscript operator — Trino's map
    # subscript RAISES on a missing key, so an untagged line item would fail the
    # whole query rather than yielding a row.
    #
    # `resource_tags`, not `tags`: `tags` is not a CUR 2.0 column name and never
    # appeared in this export. There is no `product` column here either — see
    # cur-export-schema.txt [absent] and the reconciliation scope note in locals.
    columns {
      name = "resource_tags"
      type = "map<string,string>"
    }
  }

  partition_keys {
    name = "billing_period"
    type = "string"
  }
}

################################################################################
# Estimate export + reconciliation
#
# The invocation-cost-publisher Lambda (below) also writes per-(platform, model)
# daily estimate records as Hive-partitioned NDJSON into the estimates bucket under
# estimates/usage_date=<d>/. This Glue table reads that prefix via partition projection
# (date on usage_date; platform_id is a data column, not a partition, so the
# reconciliation view can aggregate across all platforms without a per-partition
# predicate). The reconciliation view LEFT JOINs the daily estimate against the
# CUR truth so finance can watch estimate-vs-billed drift.
#
# Nothing links the writer to this table. The Lambda composes an object key from two
# environment variables and the table projects a location from two parameters, and if
# the two addresses disagree the export keeps succeeding into a prefix nothing reads:
# Athena returns zero rows from the projected locations, the view's estimate leg is
# empty, and a LEFT JOIN with an empty left side renders as a reconciliation that found
# nothing to disagree about. tests/budget_path.tftest.hcl binds the two addresses
# together, and the Lambda's own suite checks the objects it really writes against the
# columns declared here.
################################################################################

resource "aws_glue_catalog_table" "estimates" {
  database_name = aws_glue_catalog_database.cost.name
  name          = local.estimate_table_name
  table_type    = "EXTERNAL_TABLE"

  parameters = {
    classification                        = "json"
    "projection.enabled"                  = "true"
    "projection.usage_date.type"          = "date"
    "projection.usage_date.format"        = "yyyy-MM-dd"
    "projection.usage_date.range"         = "2025-01-01,NOW"
    "projection.usage_date.interval"      = "1"
    "projection.usage_date.interval.unit" = "DAYS"
    "storage.location.template"           = "s3://${aws_s3_bucket.estimates.id}/${local.estimate_prefix}/usage_date=$${usage_date}"
  }

  storage_descriptor {
    location      = "s3://${aws_s3_bucket.estimates.id}/${local.estimate_prefix}/"
    input_format  = "org.apache.hadoop.mapred.TextInputFormat"
    output_format = "org.apache.hadoop.hive.ql.io.HiveIgnoreKeyTextOutputFormat"

    ser_de_info {
      serialization_library = "org.openx.data.jsonserde.JsonSerDe"
    }

    columns {
      name = "platform_id"
      type = "string"
    }
    columns {
      name = "model_id"
      type = "string"
    }
    columns {
      name = "estimate_usd"
      type = "double"
    }
    columns {
      name = "input_tokens"
      type = "bigint"
    }
    columns {
      name = "output_tokens"
      type = "bigint"
    }
    columns {
      name = "invocation_count"
      type = "bigint"
    }
  }

  partition_keys {
    name = "usage_date"
    type = "string"
  }
}

# Reconciliation view definition, version-controlled as a saved query. Athena
# Glue VIRTUAL_VIEWs require a base64 Presto envelope whose column types must
# match exactly; a saved `CREATE OR REPLACE VIEW` is plain, reviewable SQL that
# the operator (or an analyst) runs once to materialize the view in the cost
# database. The finance dashboard reads the materialized view by name.
#
# ── Two Bedrock product codes, not one ─────────────────────────────────────
#
# Anthropic models do not bill as `AmazonBedrock`. They are sold through AWS
# Marketplace, so each model is its own billing product with its own opaque
# `line_item_product_code` — measured in a live account, `35bl0uzthq3u3dp0hocpb4n84`
# is Claude Sonnet 5, and its monthly unblended cost matches Cost Explorer's
# "Claude Sonnet 5 (Amazon Bedrock Edition)" to the cent. Those codes are per
# product and are not stable identifiers to enumerate, so this filters on the
# product *name*, which is the same string Cost Explorer shows as the service and
# the same string the Price List returns in `servicename`.
#
# Filtering on `AmazonBedrock` alone captured $0.01 of $0.78 of Claude spend in
# the month this was measured — Amazon's own models (Nova, Titan) and the Bedrock
# service charges, and none of Anthropic's.
#
# ── This view is inert until per-tenant tags reach CUR ─────────────────────
#
# The join key is a cost allocation tag, and no Bedrock line item in the measured
# account carried one — neither the marketplace rows nor the `AmazonBedrock` rows.
# Two things have to be true before it can, and neither is yet:
#
#  1. An InvokeModel call has no taggable resource of its own. Attaching a tag to
#     `bedrock-runtime` spend requires invoking through a per-tenant *application
#     inference profile* whose tags flow to CUR, in place of the raw model or
#     cross-region profile ID.
#  2. `platformid` must be activated as a cost allocation tag in Billing. Late
#     activation is repairable by a backfill (twelve months, management account);
#     spend from before the tag was on the resource is not.
#
# Until both land, `cur_truth_usd` is NULL for every row. That is reported as
# `match_state = 'no_cur_row'` rather than as a NULL delta, because a
# reconciliation that returns nothing and a reconciliation that finds no
# disagreement render identically on a dashboard, and the first one was being read
# as the second.
resource "aws_athena_named_query" "spend_reconciliation" {
  name        = "${local.prefix}-reconciliation"
  workgroup   = aws_athena_workgroup.cost.id
  database    = aws_glue_catalog_database.cost.name
  description = "Create/refresh the invocation_cost_reconciliation view (daily estimate vs CUR truth, per platform)."

  query = <<-SQL
    CREATE OR REPLACE VIEW ${local.reconciliation_view} AS
    SELECT
      e.platform_id,
      e.usage_date                        AS day,
      e.estimate_usd                      AS estimate_usd,
      c.cur_truth_usd                     AS cur_truth_usd,
      (e.estimate_usd - c.cur_truth_usd)  AS delta_usd,
      CASE WHEN c.cur_truth_usd IS NULL THEN 'no_cur_row'
           WHEN c.cur_truth_usd = 0      THEN 'cur_row_zero_cost'
           ELSE 'compared'
      END                                 AS match_state,
      CASE WHEN c.cur_truth_usd > 0
           THEN abs(e.estimate_usd - c.cur_truth_usd) / c.cur_truth_usd
           ELSE NULL
      END                                 AS delta_pct
    FROM (
      SELECT platform_id, usage_date, SUM(estimate_usd) AS estimate_usd
      FROM ${local.estimate_table_name}
      GROUP BY platform_id, usage_date
    ) e
    LEFT JOIN (
      SELECT ${local.cur_platform_tag_expr} AS platform_id,
             date_format(line_item_usage_start_date, '%Y-%m-%d') AS day,
             SUM(line_item_unblended_cost)                       AS cur_truth_usd
      FROM ${local.cur_table_name}
      WHERE ${local.cur_bedrock_filter}
        AND line_item_line_item_type = 'Usage'
        AND ${local.cur_platform_tag_expr} IS NOT NULL
      GROUP BY ${local.cur_platform_tag_expr},
               date_format(line_item_usage_start_date, '%Y-%m-%d')
    ) c ON e.platform_id = c.platform_id AND e.usage_date = c.day
  SQL
}

################################################################################
# Invocation-cost-publisher Lambda
#
# Subscribes to the account's Bedrock invocation log group, which bedrock-account owns
# and publishes over SSM, and republishes the per-invocation cost as a CloudWatch custom
# metric dimensioned by PlatformId. The Budget reconciler reads this metric via
# GetMetricData to get sub-CUR-partition in-flight cost (Bedrock invocation logs land in
# seconds; CUR partitions lag by ~24h).
#
# That makes the subscription the whole in-flight leg. When it is not delivering, the
# reconciler's GetMetricData still succeeds and returns no datapoints, which reads as
# $0 rather than as an error — so the leg fails to the same value a quiet tenant
# produces.
################################################################################

# Package the whole lambda/ directory so the generated pricing_data.py ships
# alongside the handler. Tests and bytecode caches are excluded — they never
# run in Lambda.
data "archive_file" "invocation_cost_publisher" {
  type        = "zip"
  source_dir  = "${path.module}/lambda"
  output_path = "${path.module}/build/invocation_cost_publisher.zip"
  excludes    = ["test_invocation_cost_publisher.py", "__pycache__", "requirements-test.txt"]
}

resource "aws_iam_role" "invocation_cost_publisher" {
  name = "${local.prefix}-invcost"
  tags = local.tags

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "lambda.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_cloudwatch_log_group" "invocation_cost_publisher" {
  name              = "/aws/lambda/${local.prefix}-invcost"
  retention_in_days = var.invocation_cost_publisher_log_retention_days
  kms_key_id        = var.logs_kms_key_arn
  tags              = local.tags
}

resource "aws_iam_role_policy" "invocation_cost_publisher" {
  name = "publish-cost-metric"
  role = aws_iam_role.invocation_cost_publisher.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "WriteOwnLogs"
        Effect   = "Allow"
        Action   = ["logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = ["${aws_cloudwatch_log_group.invocation_cost_publisher.arn}:*"]
      },
      {
        Sid      = "PublishMetric"
        Effect   = "Allow"
        Action   = ["cloudwatch:PutMetricData"]
        Resource = "*"
        Condition = {
          StringEquals = {
            "cloudwatch:namespace" = "agents/Bedrock"
          }
        }
      },
      {
        Sid    = "ReadPlatformIdTag"
        Effect = "Allow"
        # The publisher reads the PlatformId tag off the role that made each
        # invocation, rather than reconstructing it from the role's NAME. That is
        # the whole correctness argument for the attribution path — the writer
        # (the operator) and this reader cannot disagree about a value only one
        # of them computes — so this grant is load-bearing, not incidental.
        # Without it every lookup raises, every invocation attributes to
        # "unknown", and every tenant's in-flight spend reads zero.
        #
        # Scoped to the operator's IAM path, which is where every role it mints
        # lives. ListRoleTags is read-only and returns tags for one named role.
        Action   = ["iam:ListRoleTags"]
        Resource = ["arn:${data.aws_partition.current.partition}:iam::${data.aws_caller_identity.current.account_id}:role${local.tenant_iam_path}*"]
      },
      {
        Sid      = "WriteEstimates"
        Effect   = "Allow"
        Action   = ["s3:PutObject"]
        Resource = ["${aws_s3_bucket.estimates.arn}/${local.estimate_prefix}/*"]
      },
      {
        Sid      = "EncryptEstimates"
        Effect   = "Allow"
        Action   = ["kms:GenerateDataKey", "kms:Encrypt", "kms:DescribeKey"]
        Resource = [var.data_kms_key_arn]
        Condition = {
          # The region here is the PROVIDER's, read from data.aws_region, and it has to
          # be: the estimates bucket is created by that provider, so an S3-mediated KMS
          # request from it carries `s3.<that region>.amazonaws.com` and nothing else.
          # A region taken from anywhere the provider does not decide can disagree with
          # the bucket, and the condition then matches no request the publisher ever
          # makes — every PutObject fails on the KMS call, `_write_estimates` swallows
          # the exception (it must, so an S3 hiccup cannot poison the metric path), and
          # the handler returns status=ok on every batch while writing nothing.
          StringEquals = {
            "kms:ViaService" = ["s3.${data.aws_region.current.region}.amazonaws.com"]
          }
        }
      }
    ]
  })
}

resource "aws_lambda_function" "invocation_cost_publisher" {
  function_name    = "${local.prefix}-invcost"
  role             = aws_iam_role.invocation_cost_publisher.arn
  runtime          = "python3.12"
  handler          = "invocation_cost_publisher.handler"
  filename         = data.archive_file.invocation_cost_publisher.output_path
  source_code_hash = data.archive_file.invocation_cost_publisher.output_base64sha256
  memory_size      = 256
  timeout          = 30
  tags             = local.tags

  # Reserved concurrency — invocation logs can burst (Bedrock multi-region
  # inference profiles spawn parallel writes). Cap at a reasonable
  # parallelism so a runaway tenant can't drain the account's Lambda quota.
  reserved_concurrent_executions = 25

  environment {
    variables = {
      # No environment or cluster token is passed, on purpose. The publisher does
      # not derive the PlatformId dimension from anything it is configured with —
      # it reads the tag the operator stamped on the invoking role. A token here
      # would be a second place the identity is decided, which is precisely the
      # arrangement that made the dimension disagree with every reader.
      ESTIMATE_BUCKET     = aws_s3_bucket.estimates.id
      ESTIMATE_PREFIX     = local.estimate_prefix
      ESTIMATE_KMS_KEY_ID = var.data_kms_key_arn
      # Per-token governance estimate for imported (Custom Model Import) models,
      # which are capacity-billed and carry no pricing-table row. 0 leaves them
      # unpriced-but-observable (UnpricedInvocations); a positive value brings
      # imported spend into the kill-switch cost signal. See the Lambda header.
      IMPORTED_MODEL_ESTIMATE_USD_PER_MTOKENS = tostring(var.imported_model_estimate_usd_per_mtokens)
    }
  }

  tracing_config {
    mode = "Active"
  }

  depends_on = [aws_cloudwatch_log_group.invocation_cost_publisher]
}

# The Bedrock invocation log group is an account+region singleton owned by
# bedrock-account. Read from its published contract rather than taken as an input
# from a terragrunt `dependency`: a dependency across roots resolves at PARSE time,
# so this root could not even `init` before the account's logging existed.
data "aws_ssm_parameter" "bedrock_invocation_log_group" {
  name = "/eks-agent-platform/org/bedrock-account/invocation_log_group"
}

# CloudWatch Logs is granted the invoke, narrowed to the one log group it may deliver
# from. Every part of the ARN is derived rather than configured — the region from the
# provider that creates the subscription filter, the account from the caller, the group
# name from the account contract — because a resource policy is evaluated on every
# invoke, so a part that disagrees denies every one of them.
#
# What a denial does NOT do is change the subscription filter, which goes on existing
# and describing itself as healthy while nothing is delivered. The Lambda never runs, so
# it has no errors and writes no logs, and the operator's in-flight leg reads $0 for
# every tenant through a GetMetricData call that succeeds with no datapoints.
#
# There is one signal, and it is not in this account's hands: CloudWatch Logs publishes
# AWS/Logs DeliveryErrors — log events for which an error was received forwarding to the
# subscription destination. Nothing in this repo alarms on it. It is the first thing to
# look at when the estimate table is empty and the publisher's own log group is silent,
# because a Lambda that is never invoked leaves no other trace.
#
# The principal is the REGIONAL form. AWS's published add-permission example uses the
# non-regional logs.amazonaws.com and both are accepted, so this is not a place to
# "correct" on the strength of the doc alone: landing-zone's logs CMK key policy grants
# the same regional principal, and CreateLogGroup with a KMS key fails loudly when that
# string does not match — which is the evidence that this is the principal CloudWatch
# Logs actually presents in this partition.
resource "aws_lambda_permission" "invocation_cost_publisher_logs" {
  statement_id  = "AllowCloudWatchLogsInvoke"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.invocation_cost_publisher.function_name
  principal     = "logs.${data.aws_region.current.region}.amazonaws.com"
  source_arn    = "arn:${data.aws_partition.current.partition}:logs:${data.aws_region.current.region}:${data.aws_caller_identity.current.account_id}:log-group:${local.bedrock_invocation_log_group}:*"

  # The service principal is regional but not account-scoped on its own, so the source
  # account is stated alongside the ARN — AWS's own procedure for a CloudWatch Logs
  # destination passes both, and without it the grant's only account binding is a
  # substring of the ARN.
  source_account = data.aws_caller_identity.current.account_id
}

resource "aws_cloudwatch_log_subscription_filter" "invocations" {
  name            = "${local.prefix}-invcost"
  log_group_name  = local.bedrock_invocation_log_group
  filter_pattern  = "" # match everything; the Lambda decides what counts
  destination_arn = aws_lambda_function.invocation_cost_publisher.arn
  distribution    = "ByLogStream"

  depends_on = [aws_lambda_permission.invocation_cost_publisher_logs]
}

################################################################################
# Account contract
#
# Published under /eks-agent-platform/org/, which no cluster subtree can collide
# with: a cluster name is `<environment>-<clusterBase>` and `org` is a reserved
# environment token with no base.
#
# The operator cannot read these. Its whole configuration is one recursive
# GetParametersByPath sweep of its OWN cluster prefix, so cost-access republishes
# each handle under /eks-agent-platform/<cluster>/cost-pipeline/, which is where the
# operator looks for them.
################################################################################

# ssm-consumer: whoever runs the reconciliation by hand — the workgroup the
# spend_reconciliation named query lives in, and the only one that enforces SSE-KMS
# results on the account key. No component reads it: each cluster mints its own
# workgroup in cost-access.
resource "aws_ssm_parameter" "athena_workgroup" {
  name  = "/eks-agent-platform/org/cost-pipeline/athena_workgroup"
  type  = "String"
  value = aws_athena_workgroup.cost.name
  tags  = local.tags
}

resource "aws_ssm_parameter" "athena_database" {
  name  = "/eks-agent-platform/org/cost-pipeline/athena_database"
  type  = "String"
  value = aws_glue_catalog_database.cost.name
  tags  = local.tags
}

resource "aws_ssm_parameter" "cur_table_name" {
  name  = "/eks-agent-platform/org/cost-pipeline/cur_table_name"
  type  = "String"
  value = local.cur_table_name
  tags  = local.tags
}

# ssm-consumer: whoever queries the account — the estimates table the reconciliation
# view joins against. The operator never names it: it reads the view's inputs through
# cost-access's per-cluster republish, not the account's query surface.
resource "aws_ssm_parameter" "estimate_table_name" {
  name  = "/eks-agent-platform/org/cost-pipeline/estimate_table_name"
  type  = "String"
  value = local.estimate_table_name
  tags  = local.tags
}

# ssm-consumer: whoever queries the account — the view name to SELECT from. It is
# created by the spend_reconciliation named query rather than by terraform, so this is
# the only place its name is written down for a caller.
resource "aws_ssm_parameter" "reconciliation_view" {
  name  = "/eks-agent-platform/org/cost-pipeline/reconciliation_view"
  type  = "String"
  value = local.reconciliation_view
  tags  = local.tags
}

################################################################################
# PlatformId cost-allocation tag — account-global, and the reason the CUR leg of
# every budget can read zero while every query succeeds.
#
# Activating this key is what puts it into the report at all. CUR 2.0 carries one
# `tags` column of type map<string,string> holding every tag source at once, and a key
# appears in that map only once it has been activated as a cost-allocation tag — so
# until then `element_at(tags, 'resourceTags/PlatformId')` is NULL on every row, the
# reconciler's predicate matches nothing, and every tenant reads zero spend through a
# query that ran and returned. Nothing goes red.
#
# ─── why terraform asserts this rather than owning it ───
#
# AWS offers a user-defined key for activation only once it has OBSERVED a resource
# carrying it, then takes up to 24h to list it and up to 24h more to activate it. So
# the activation cannot happen in the same apply that first stamps the key. That much
# is a sequencing problem, and a count gate would be the obvious answer.
#
# It is not, because terraform cannot see any of the three things it would need:
#
#   The gate has no signal. `aws_ce_tags` — the only Cost Explorer data source that
#   exists — reads cost DATA dimensions, and a user-defined key appears there only
#   once it is ALREADY an active cost allocation tag. Verified against the live
#   account: it returns 3 keys, every one of them Active, with zero overlap against
#   the 1048 Inactive ones. So "wait until the key is observed, then activate it"
#   waits for the thing it is trying to cause.
#
#   Nothing can see an inactive key. `ListCostAllocationTags` is the API that lists
#   what is available to activate, and the provider ships no data source for it.
#
#   And the resource cannot report its own failure. `aws_ce_cost_allocation_tag`
#   creates with `_, err := conn.UpdateCostAllocationTagsStatus(ctx, input)`, and
#   that API returns HTTP 200 with a per-key `TagKeysNotFoundException` inside an
#   `Errors` array which the `_` discards. Activating a key AWS has never seen
#   reports `1 added` and does nothing at all.
#
# A resource that cannot be gated, cannot be verified, and reports success when it
# no-ops is not ownership; it is the failure class this pipeline exists to remove,
# declared in HCL. So the activation is a one-time human act, and what lives here is
# the assertion that it happened.
#
# The same data source that makes a useless gate makes an exact verifier: because it
# returns only activated keys, presence IS activation. This component still stamps
# PlatformId on its own buckets, which is what puts the key into AWS's inventory so a
# human has something to activate.
################################################################################

data "aws_ce_tags" "observed" {
  provider = aws.us_east_1

  # plantimestamp(), not timestamp(). timestamp() is an APPLY-time value, so the
  # provider cannot read this data source during plan, `tags` comes back "known after
  # apply", and a count derived from it is rejected outright — the component becomes
  # permanently unplannable with a message telling the operator to run with -exclude.
  # Verified against the live account rather than reasoned about: with timestamp() the
  # plan errors on Invalid count argument; with plantimestamp() it resolves.
  time_period {
    start = formatdate("YYYY-MM-DD", timeadd(plantimestamp(), "-720h"))
    end   = formatdate("YYYY-MM-DD", plantimestamp())
  }
}

locals {
  # Both keys, because they attribute different halves of the bill and neither covers
  # the other.
  #
  #   PlatformId              a RESOURCE tag, carried by the tenant's datastores. It
  #                           reaches the CUR's resource_tags map and is how buckets,
  #                           databases and queues attribute.
  #
  #   iamPrincipal/PlatformId an IAM PRINCIPAL tag, carried by the tenant's role. A
  #                           model invocation is not a taggable resource, so no
  #                           resource tag is ever populated on one — AWS attributes
  #                           Bedrock spend by the calling identity instead, and this
  #                           is the only column that can see it.
  #
  # Activating one and not the other produces a budget that is confidently wrong in a
  # specific direction rather than obviously broken.
  required_cost_allocation_tags = ["PlatformId", "iamPrincipal/PlatformId"]

  inactive_cost_allocation_tags = [
    for k in local.required_cost_allocation_tags :
    k if !contains(data.aws_ce_tags.observed.tags, k)
  ]
}

check "the_cost_allocation_tags_are_active" {
  assert {
    condition = length(local.inactive_cost_allocation_tags) == 0
    error_message = <<-EOT
      These cost-allocation tag keys are not active in Cost Explorer, so the CUR carries no
      column for them and every BudgetPolicy's billed leg reads zero through a query that
      succeeds: ${join(", ", local.inactive_cost_allocation_tags)}

      Activation is a one-time act and terraform cannot do it. The provider's resource calls
      UpdateCostAllocationTagsStatus and discards the per-key error the API returns in a 200,
      so declaring it here would report success while doing nothing.

        aws ce update-cost-allocation-tags-status --region us-east-1 \
          --cost-allocation-tags-status ${join(" ", [
    for k in local.required_cost_allocation_tags : "TagKey=${k},Status=Active"
])}

      A key is only listed for activation once AWS has observed a resource carrying it —
      up to 24h — and takes up to 24h more to activate. This component stamps PlatformId on
      its own buckets so the key enters that inventory at install rather than when the first
      tenant arrives. For iamPrincipal/PlatformId the trigger is a call, not a resource: the
      key appears once a role carrying the tag has invoked Bedrock at least once.

      Activating late is repairable: a management account can backfill up to twelve months,
      and that updates Cost Explorer, Data Exports and the CUR on their next refresh. What no
      backfill recovers is spend from before the tag was ON the resource — backfill applies an
      activation status to history, it does not invent tag values. So the loud warning is about
      the stamp, not the switch, and it stays loud because a missing stamp reads as low spend
      rather than as an error.
    EOT
}
}

# Handles cost-access needs to mint each cluster's operator grant. ARNs are published
# rather than left to be reconstructed from names: a consumer composing
# `arn:aws:glue:<region>:<account>:database/<name>` has to get three more things
# right than it has to know, and a grant scoped to a mis-composed ARN denies silently.
#
# The account WORKGROUP's ARN is not among them. Each cluster mints its own workgroup
# in cost-access and scopes its grant to that one; this account workgroup exists to
# hold the reconciliation named query, which nothing grants on.
resource "aws_ssm_parameter" "athena_database_arn" {
  name  = "/eks-agent-platform/org/cost-pipeline/athena_database_arn"
  type  = "String"
  value = aws_glue_catalog_database.cost.arn
  tags  = local.tags
}

# The results bucket by name, alongside its ARN below. The ARN is what cost-access
# scopes the operator's grant to; the name is for whoever addresses the bucket directly
# — a preflight checking the grant covers what the workgroup writes to, or an analyst.
#
# It is not part of the operator's configuration. The workgroup sets
# enforce_workgroup_configuration with an output location, so Athena ignores any
# ResultConfiguration a caller sends: an operator holding this name could do nothing
# with it.
resource "aws_ssm_parameter" "athena_results_bucket" {
  name  = "/eks-agent-platform/org/cost-pipeline/athena_results_bucket"
  type  = "String"
  value = aws_s3_bucket.athena_results.id
  tags  = local.tags
}

resource "aws_ssm_parameter" "athena_results_bucket_arn" {
  name  = "/eks-agent-platform/org/cost-pipeline/athena_results_bucket_arn"
  type  = "String"
  value = aws_s3_bucket.athena_results.arn
  tags  = local.tags
}

resource "aws_ssm_parameter" "cur_bucket_arn" {
  name  = "/eks-agent-platform/org/cost-pipeline/cur_bucket_arn"
  type  = "String"
  value = local.cur_export_arn
  tags  = local.tags
}

# The key this component encrypts cost data with.
#
# Published because there is exactly one authority for it and it is here. This value
# governs three things at once — the Athena results bucket's SSE default, the
# workgroup's ENFORCED result encryption, and the SSE-KMS header the cost publisher
# sets on every estimate object — and cost-access needs the same ARN for one thing:
# the resource its operator grant is scoped to.
#
# That asymmetry is why this is published rather than taken as an input on both sides
# and compared. A per-cluster input could not be right differently; it could only agree
# or be a bug. And the bug is silent: a grant naming a key the workgroup does not use
# leaves every query failing at the SSE-KMS WRITE step — not the read — so the
# reconciler returns before the kill-switch block and every budget goes stale with
# nothing anywhere going red.
#
# It cannot be verified per cluster the way tenant_iam_path is, either. landing-zone
# mints one secrets CMK per ENVIRONMENT (alias/<environment>-platform-secrets) and
# there is no `org` secrets root, so this account root is handed whichever
# environment's key the installer ran with. A cluster comparing its own environment's
# key against this one would fail two of three clusters by construction — a gate that
# cries wolf on a correctly built cluster, which is the thing this suite refuses to
# ship.
resource "aws_ssm_parameter" "data_kms_key_arn" {
  name  = "/eks-agent-platform/org/cost-pipeline/data_kms_key_arn"
  type  = "String"
  value = var.data_kms_key_arn
  tags  = local.tags
}

# The IAM path this component scoped the publisher's tag-read grant to. Published so
# every cluster's cost-access can compare it against that cluster's agent-iam
# contract and refuse the operator grant if they have drifted — the account cannot
# read a per-cluster parameter, but each cluster can read both.
resource "aws_ssm_parameter" "tenant_iam_path" {
  name  = "/eks-agent-platform/org/cost-pipeline/tenant_iam_path"
  type  = "String"
  value = local.tenant_iam_path
  tags  = local.tags
}
