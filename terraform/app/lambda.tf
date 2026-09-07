locals {
  build_dir = "${path.module}/../../build"

  lambdas = {
    api = {
      timeout = 20

      environment = {
        REDDIT_TOKEN_SECRET_ID = var.reddit_token_secret_arn
        BASE_URL               = local.base_url
        FROM_EMAIL_ADDRESS     = local.from_address
        ENABLE_INDEXING        = tostring(var.enable_indexing)
        SIGNING_KEY_SECRET_ID  = aws_secretsmanager_secret.signing_key.arn
        DSQL_HOST              = local.main_dsql
        DSQL_SCHEMA            = "public"
      }
    }

    ops = {
      timeout = 600

      environment = {
        DSQL_HOST   = local.main_dsql
        DSQL_SCHEMA = "public"
      }
    }
  }
}

data "aws_iam_policy" "basic_execution" {
  name        = "AWSLambdaBasicExecutionRole"
  path_prefix = "/service-role/"
}

data "aws_iam_policy_document" "lambda_assume_role" {
  statement {
    actions = ["sts:AssumeRole"]

    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

ephemeral "aws_secretsmanager_random_password" "key" {
  password_length     = 64
  exclude_punctuation = true
}

resource "aws_secretsmanager_secret" "signing_key" {
  name_prefix             = "${local.prefix}-signing-key-"
  description             = "The HMAC key for tokens and sessions."
  recovery_window_in_days = 30
}

resource "aws_secretsmanager_secret_version" "signing_key" {
  secret_id = aws_secretsmanager_secret.signing_key.id

  secret_string_wo = (
    ephemeral.aws_secretsmanager_random_password.key.random_password
  )

  secret_string_wo_version = 1
}

resource "aws_iam_role" "lambda" {
  name_prefix        = "${local.prefix}-lambda-"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume_role.json
}

resource "aws_iam_role_policy_attachment" "lambda_basic" {
  role       = aws_iam_role.lambda.name
  policy_arn = data.aws_iam_policy.basic_execution.arn
}

data "aws_iam_policy_document" "read_signing_key" {
  statement {
    actions   = ["secretsmanager:GetSecretValue"]
    resources = [aws_secretsmanager_secret.signing_key.arn]
  }
}

resource "aws_iam_role_policy" "read_signing_key" {
  name   = "read-signing-key"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.read_signing_key.json
}

data "aws_iam_policy_document" "connect_to_database" {
  statement {
    actions = ["dsql:DbConnectAdmin"]
    resources = [
      data.terraform_remote_state.database.outputs.main_cluster_arn
    ]
  }
}

resource "aws_iam_role_policy" "connect_to_database" {
  name   = "connect-to-database"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.connect_to_database.json
}

data "aws_iam_policy_document" "send_sign_in_code" {
  statement {
    actions = ["ses:SendEmail"]

    resources = [
      format(
        "arn:%s:ses:%s:%s:identity/*",
        data.aws_partition.current.partition,
        data.aws_region.current.region,
        data.aws_caller_identity.current.account_id,
      ),
    ]

    condition {
      test     = "StringEquals"
      variable = "ses:FromAddress"
      values   = [local.from_address]
    }
  }
}

resource "aws_iam_role_policy" "send_sign_in_code" {
  name   = "send-sign-in-code"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.send_sign_in_code.json
}

resource "aws_cloudwatch_log_group" "lambda" {
  for_each          = local.lambdas
  name              = "/aws/lambda/${local.prefix}-${each.key}"
  retention_in_days = 90
}

resource "aws_s3_bucket" "build" {
  bucket = format(
    "%s-build-%s-%s",
    local.prefix,
    data.aws_caller_identity.current.account_id,
    data.aws_region.current.region,
  )
}

resource "aws_s3_bucket_ownership_controls" "build" {
  bucket = aws_s3_bucket.build.id

  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_public_access_block" "build" {
  bucket                  = aws_s3_bucket.build.id
  block_public_acls       = true
  ignore_public_acls      = true
  block_public_policy     = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_lifecycle_configuration" "build" {
  bucket = aws_s3_bucket.build.id

  rule {
    id     = "expire-old-objects"
    status = "Enabled"

    filter {}

    expiration {
      days = 30
    }

    abort_incomplete_multipart_upload {
      days_after_initiation = 1
    }
  }
}

resource "aws_s3_object" "lambda" {
  for_each    = local.lambdas
  bucket      = aws_s3_bucket.build.bucket
  key         = "artifacts/${each.key}.zip"
  source      = "${local.build_dir}/${each.key}.zip"
  source_hash = filemd5("${local.build_dir}/${each.key}.zip")
}

resource "aws_lambda_function" "lambda" {
  for_each         = local.lambdas
  function_name    = "${local.prefix}-${each.key}"
  runtime          = "provided.al2023"
  handler          = "bootstrap"
  architectures    = ["arm64"]
  memory_size      = 256
  timeout          = each.value.timeout
  role             = aws_iam_role.lambda.arn
  s3_bucket        = aws_s3_object.lambda[each.key].bucket
  s3_key           = aws_s3_object.lambda[each.key].key
  source_code_hash = filebase64sha256("${local.build_dir}/${each.key}.zip")

  environment {
    variables = each.value.environment
  }

  depends_on = [
    aws_cloudwatch_log_group.lambda,
    aws_secretsmanager_secret_version.signing_key,
  ]
}

data "aws_iam_policy_document" "read_reddit_token" {
  count = var.reddit_token_secret_arn == "" ? 0 : 1

  statement {
    actions   = ["secretsmanager:GetSecretValue"]
    resources = [var.reddit_token_secret_arn]
  }
}

resource "aws_iam_role_policy" "read_reddit_token" {
  count = var.reddit_token_secret_arn == "" ? 0 : 1

  name   = "read-reddit-token"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.read_reddit_token[0].json
}
