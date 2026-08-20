provider "aws" {
  region = var.region
}

data "aws_caller_identity" "current" {}

data "aws_partition" "current" {}

data "aws_route53_zone" "main" {
  name = regex("^[^.]+[.](.*)$", var.domain_name)[0]
}

locals {
  account   = data.aws_caller_identity.current.account_id
  partition = data.aws_partition.current.partition
  zone_id   = data.aws_route53_zone.main.zone_id

  base_url     = "https://${var.domain_name}"
  from_address = "no-reply@${var.domain_name}"
  test_address = "test@${var.domain_name}"

  server_zip      = "${path.module}/../build/server.zip"
  test_runner_zip = "${path.module}/../build/test-runner.zip"

  main_dsql = "${aws_dsql_cluster.main.identifier}.dsql.${var.region}.on.aws"
  test_dsql = "${aws_dsql_cluster.test.identifier}.dsql.${var.region}.on.aws"

  signing_key = ephemeral.aws_secretsmanager_random_password.key.random_password

  validation  = tolist(aws_acm_certificate.main.domain_validation_options)
  dkim_tokens = aws_sesv2_email_identity.main.dkim_signing_attributes[0].tokens

  cloudfront_zone_id = "Z2FDTNDATAQYW2"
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

resource "aws_dsql_cluster" "main" {
  deletion_protection_enabled = false
}

resource "aws_dsql_cluster" "test" {
  deletion_protection_enabled = false
}

ephemeral "aws_secretsmanager_random_password" "key" {
  password_length     = 64
  exclude_punctuation = true
}

resource "aws_secretsmanager_secret" "signing_key" {
  name_prefix = "${var.name}-signing-key-"
  description = "The HMAC key for tokens and sessions."
}

resource "aws_secretsmanager_secret_version" "signing_key" {
  secret_id                = aws_secretsmanager_secret.signing_key.id
  secret_string_wo         = local.signing_key
  secret_string_wo_version = 1
}

resource "aws_iam_role" "main" {
  name_prefix        = "${var.name}-main-"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume_role.json
}

resource "aws_iam_role_policy_attachment" "main_basic" {
  role       = aws_iam_role.main.name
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
  role   = aws_iam_role.main.id
  policy = data.aws_iam_policy_document.read_signing_key.json
}

data "aws_iam_policy_document" "connect_to_the_database" {
  statement {
    actions   = ["dsql:DbConnectAdmin"]
    resources = [aws_dsql_cluster.main.arn]
  }
}

resource "aws_iam_role_policy" "connect_to_the_database" {
  name   = "connect-to-the-database"
  role   = aws_iam_role.main.id
  policy = data.aws_iam_policy_document.connect_to_the_database.json
}

data "aws_iam_policy_document" "send_the_sign_in_code" {
  statement {
    actions = ["ses:SendEmail"]

    resources = [
      "arn:${local.partition}:ses:${var.region}:${local.account}:identity/*",
    ]

    condition {
      test     = "StringEquals"
      variable = "ses:FromAddress"
      values   = [local.from_address]
    }
  }
}

resource "aws_iam_role_policy" "send_the_sign_in_code" {
  name   = "send-the-sign-in-code"
  role   = aws_iam_role.main.id
  policy = data.aws_iam_policy_document.send_the_sign_in_code.json
}

resource "aws_cloudwatch_log_group" "main" {
  name              = "/aws/lambda/${var.name}-main"
  retention_in_days = 90
}

resource "aws_lambda_function" "main" {
  function_name    = "${var.name}-main"
  runtime          = "provided.al2023"
  handler          = "bootstrap"
  architectures    = ["arm64"]
  memory_size      = 256
  timeout          = 30
  role             = aws_iam_role.main.arn
  s3_bucket        = aws_s3_object.server.bucket
  s3_key           = aws_s3_object.server.key
  source_code_hash = filebase64sha256(local.server_zip)

  environment {
    variables = {
      BASE_URL              = local.base_url
      EMAIL_FROM_ADDRESS    = "Cram MCP <${local.from_address}>"
      SIGNING_KEY_SECRET_ID = aws_secretsmanager_secret.signing_key.arn
      DSQL_HOST             = local.main_dsql
    }
  }

  depends_on = [
    aws_cloudwatch_log_group.main,
    aws_secretsmanager_secret_version.signing_key,
  ]
}

resource "aws_lambda_function_url" "main" {
  function_name      = aws_lambda_function.main.function_name
  authorization_type = "AWS_IAM"
  invoke_mode        = "BUFFERED"
}

resource "aws_cloudwatch_log_group" "ops" {
  name              = "/aws/lambda/${var.name}-ops"
  retention_in_days = 90
}

resource "aws_lambda_function" "ops" {
  function_name    = "${var.name}-ops"
  runtime          = "provided.al2023"
  handler          = "bootstrap"
  architectures    = ["arm64"]
  memory_size      = 256
  timeout          = 600
  role             = aws_iam_role.main.arn
  s3_bucket        = aws_s3_object.server.bucket
  s3_key           = aws_s3_object.server.key
  source_code_hash = filebase64sha256(local.server_zip)

  environment {
    variables = {
      HANDLER   = "ops"
      DSQL_HOST = local.main_dsql
    }
  }

  depends_on = [aws_cloudwatch_log_group.ops]
}

data "aws_iam_policy_document" "edge_assume_role" {
  statement {
    actions = ["sts:AssumeRole"]

    principals {
      type = "Service"

      identifiers = [
        "lambda.amazonaws.com",
        "edgelambda.amazonaws.com",
      ]
    }
  }
}

resource "aws_iam_role" "edge" {
  name_prefix        = "${var.name}-edge-"
  assume_role_policy = data.aws_iam_policy_document.edge_assume_role.json
}

resource "aws_iam_role_policy_attachment" "edge_basic" {
  role       = aws_iam_role.edge.name
  policy_arn = data.aws_iam_policy.basic_execution.arn
}

data "archive_file" "edge" {
  type        = "zip"
  source_file = "${path.module}/../edge/index.js"
  output_path = "${path.module}/../build/edge.zip"
}

resource "aws_lambda_function" "edge" {
  region           = "us-east-1"
  function_name    = "${var.name}-edge"
  runtime          = "nodejs22.x"
  handler          = "index.handler"
  role             = aws_iam_role.edge.arn
  timeout          = 5
  memory_size      = 128
  filename         = data.archive_file.edge.output_path
  source_code_hash = data.archive_file.edge.output_base64sha256
  publish          = true
}

resource "aws_acm_certificate" "main" {
  region            = "us-east-1"
  domain_name       = var.domain_name
  validation_method = "DNS"

  lifecycle {
    create_before_destroy = true
  }
}

resource "aws_route53_record" "certificate" {
  count = 1

  zone_id         = local.zone_id
  name            = local.validation[0].resource_record_name
  type            = local.validation[0].resource_record_type
  records         = [local.validation[0].resource_record_value]
  ttl             = 60
  allow_overwrite = true
}

resource "aws_acm_certificate_validation" "main" {
  region          = "us-east-1"
  certificate_arn = aws_acm_certificate.main.arn

  validation_record_fqdns = [
    for record in aws_route53_record.certificate : record.fqdn
  ]
}

data "aws_cloudfront_cache_policy" "disabled" {
  name = "Managed-CachingDisabled"
}

data "aws_cloudfront_origin_request_policy" "all_viewer" {
  name = "Managed-AllViewerExceptHostHeader"
}

resource "aws_cloudfront_origin_access_control" "main" {
  name                              = var.name
  origin_access_control_origin_type = "lambda"
  signing_behavior                  = "always"
  signing_protocol                  = "sigv4"
}

resource "aws_cloudfront_distribution" "main" {
  enabled         = true
  comment         = "Cram MCP server."
  http_version    = "http2and3"
  is_ipv6_enabled = true
  aliases         = [var.domain_name]

  origin {
    origin_id                = "function"
    origin_access_control_id = aws_cloudfront_origin_access_control.main.id

    domain_name = format(
      "%s.lambda-url.%s.on.aws",
      aws_lambda_function_url.main.url_id,
      var.region,
    )

    custom_origin_config {
      http_port              = 80
      https_port             = 443
      origin_protocol_policy = "https-only"
      origin_ssl_protocols   = ["TLSv1.2"]
    }
  }

  default_cache_behavior {
    target_origin_id       = "function"
    viewer_protocol_policy = "redirect-to-https"
    cached_methods         = ["GET", "HEAD"]
    cache_policy_id        = data.aws_cloudfront_cache_policy.disabled.id

    allowed_methods = [
      "GET", "HEAD", "OPTIONS", "PUT", "POST", "PATCH", "DELETE",
    ]

    origin_request_policy_id = (
      data.aws_cloudfront_origin_request_policy.all_viewer.id
    )

    lambda_function_association {
      event_type   = "origin-request"
      include_body = true
      lambda_arn   = aws_lambda_function.edge.qualified_arn
    }

    lambda_function_association {
      event_type = "origin-response"
      lambda_arn = aws_lambda_function.edge.qualified_arn
    }
  }

  restrictions {
    geo_restriction {
      restriction_type = "none"
    }
  }

  viewer_certificate {
    acm_certificate_arn      = aws_acm_certificate.main.arn
    ssl_support_method       = "sni-only"
    minimum_protocol_version = "TLSv1.2_2021"
  }

  depends_on = [aws_acm_certificate_validation.main]
}

resource "aws_lambda_permission" "url" {
  statement_id           = "AllowCloudFrontUrl"
  function_name          = aws_lambda_function.main.function_name
  action                 = "lambda:InvokeFunctionUrl"
  principal              = "cloudfront.amazonaws.com"
  function_url_auth_type = "AWS_IAM"
  source_arn             = aws_cloudfront_distribution.main.arn
}

resource "aws_lambda_permission" "invoke" {
  statement_id             = "AllowCloudFrontInvoke"
  function_name            = aws_lambda_function.main.function_name
  action                   = "lambda:InvokeFunction"
  principal                = "cloudfront.amazonaws.com"
  invoked_via_function_url = true
  source_arn               = aws_cloudfront_distribution.main.arn
}

resource "aws_route53_record" "ipv4" {
  zone_id = local.zone_id
  name    = var.domain_name
  type    = "A"

  alias {
    name                   = aws_cloudfront_distribution.main.domain_name
    zone_id                = local.cloudfront_zone_id
    evaluate_target_health = false
  }
}

resource "aws_route53_record" "ipv6" {
  zone_id = local.zone_id
  name    = var.domain_name
  type    = "AAAA"

  alias {
    name                   = aws_cloudfront_distribution.main.domain_name
    zone_id                = local.cloudfront_zone_id
    evaluate_target_health = false
  }
}

resource "aws_sesv2_email_identity" "main" {
  email_identity = var.domain_name
}

resource "aws_route53_record" "dkim" {
  count = 3

  zone_id = local.zone_id
  name    = "${local.dkim_tokens[count.index]}._domainkey.${var.domain_name}"
  type    = "CNAME"
  ttl     = 300
  records = ["${local.dkim_tokens[count.index]}.dkim.amazonses.com"]
}

resource "aws_route53_record" "mail" {
  zone_id = local.zone_id
  name    = var.domain_name
  type    = "MX"
  ttl     = 300
  records = ["10 inbound-smtp.${var.region}.amazonaws.com"]
}

resource "aws_s3_bucket" "artifacts" {
  bucket = "${var.name}-artifacts-${local.account}-${var.region}"
}

resource "aws_s3_bucket_ownership_controls" "artifacts" {
  bucket = aws_s3_bucket.artifacts.id

  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_public_access_block" "artifacts" {
  bucket                  = aws_s3_bucket.artifacts.id
  block_public_acls       = true
  ignore_public_acls      = true
  block_public_policy     = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_lifecycle_configuration" "artifacts" {
  bucket = aws_s3_bucket.artifacts.id

  rule {
    id     = "expire-old-artifacts"
    status = "Enabled"

    filter {}

    expiration {
      days = 30
    }

    abort_incomplete_multipart_upload {
      days_after_initiation = 7
    }
  }
}

resource "aws_s3_object" "server" {
  bucket      = aws_s3_bucket.artifacts.id
  key         = "server.zip"
  source      = local.server_zip
  source_hash = filemd5(local.server_zip)
}

resource "aws_s3_object" "test_runner" {
  bucket      = aws_s3_bucket.artifacts.id
  key         = "test-runner.zip"
  source      = local.test_runner_zip
  source_hash = filemd5(local.test_runner_zip)
}

resource "aws_s3_bucket" "test" {
  bucket = "${var.name}-test-${local.account}-${var.region}"
}

resource "aws_s3_bucket_ownership_controls" "test" {
  bucket = aws_s3_bucket.test.id

  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_public_access_block" "test" {
  bucket                  = aws_s3_bucket.test.id
  block_public_acls       = true
  ignore_public_acls      = true
  block_public_policy     = false
  restrict_public_buckets = false
}

data "aws_iam_policy_document" "test_bucket" {
  statement {
    principals {
      type        = "AWS"
      identifiers = ["*"]
    }

    actions   = ["s3:GetObject"]
    resources = ["${aws_s3_bucket.test.arn}/mcp-inspector.json"]
  }
}

resource "aws_s3_bucket_policy" "test" {
  bucket = aws_s3_bucket.test.id
  policy = data.aws_iam_policy_document.test_bucket.json

  depends_on = [aws_s3_bucket_public_access_block.test]
}

resource "aws_iam_role" "test_runner" {
  name_prefix        = "${var.name}-test-runner-"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume_role.json
}

resource "aws_iam_role_policy_attachment" "test_runner_basic" {
  role       = aws_iam_role.test_runner.name
  policy_arn = data.aws_iam_policy.basic_execution.arn
}

data "aws_iam_policy_document" "connect_to_the_test_database" {
  statement {
    actions   = ["dsql:DbConnectAdmin"]
    resources = [aws_dsql_cluster.test.arn]
  }
}

resource "aws_iam_role_policy" "connect_to_the_test_database" {
  name   = "connect-to-the-test-database"
  role   = aws_iam_role.test_runner.id
  policy = data.aws_iam_policy_document.connect_to_the_test_database.json
}

data "aws_iam_policy_document" "read_the_test_binary" {
  statement {
    actions   = ["s3:GetObject"]
    resources = ["${aws_s3_bucket.artifacts.arn}/*"]
  }
}

resource "aws_iam_role_policy" "read_the_test_binary" {
  name   = "read-the-test-binary"
  role   = aws_iam_role.test_runner.id
  policy = data.aws_iam_policy_document.read_the_test_binary.json
}

resource "aws_cloudwatch_log_group" "test_runner" {
  name              = "/aws/lambda/${var.name}-test-runner"
  retention_in_days = 90
}

resource "aws_lambda_function" "test_runner" {
  function_name    = "${var.name}-test-runner"
  runtime          = "provided.al2023"
  handler          = "bootstrap"
  architectures    = ["arm64"]
  memory_size      = 1024
  timeout          = 60
  role             = aws_iam_role.test_runner.arn
  s3_bucket        = aws_s3_object.test_runner.bucket
  s3_key           = aws_s3_object.test_runner.key
  source_code_hash = filebase64sha256(local.test_runner_zip)

  environment {
    variables = {
      TEST_CLUSTER_ENDPOINT = local.test_dsql
    }
  }

  depends_on = [aws_cloudwatch_log_group.test_runner]
}

resource "aws_sns_topic" "test_inbox" {
  name_prefix = "${var.name}-test-inbox-"
}

data "aws_iam_policy_document" "test_inbox" {
  statement {
    principals {
      type        = "Service"
      identifiers = ["ses.amazonaws.com"]
    }

    actions   = ["sns:Publish"]
    resources = [aws_sns_topic.test_inbox.arn]

    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [local.account]
    }
  }
}

resource "aws_sns_topic_policy" "test_inbox" {
  arn    = aws_sns_topic.test_inbox.arn
  policy = data.aws_iam_policy_document.test_inbox.json
}

resource "aws_ses_receipt_rule_set" "test_inbox" {
  rule_set_name = "${var.name}-test-inbox"
}

resource "aws_ses_receipt_rule" "test_inbox" {
  name          = "test-inbox"
  rule_set_name = aws_ses_receipt_rule_set.test_inbox.rule_set_name
  enabled       = true
  scan_enabled  = false
  recipients    = [local.test_address]

  sns_action {
    topic_arn = aws_sns_topic.test_inbox.arn
    position  = 1
  }

  depends_on = [aws_sns_topic_policy.test_inbox]
}

resource "aws_ses_active_receipt_rule_set" "test_inbox" {
  rule_set_name = aws_ses_receipt_rule_set.test_inbox.rule_set_name

  depends_on = [aws_ses_receipt_rule.test_inbox]
}

resource "aws_cloudwatch_log_group" "test_inbox" {
  name              = "/aws/lambda/${var.name}-test-inbox"
  retention_in_days = 90
}

resource "aws_lambda_function" "test_inbox" {
  function_name    = "${var.name}-test-inbox"
  runtime          = "provided.al2023"
  handler          = "bootstrap"
  architectures    = ["arm64"]
  memory_size      = 256
  timeout          = 30
  role             = aws_iam_role.main.arn
  s3_bucket        = aws_s3_object.server.bucket
  s3_key           = aws_s3_object.server.key
  source_code_hash = filebase64sha256(local.server_zip)

  environment {
    variables = {
      HANDLER = "inbox"
    }
  }

  depends_on = [aws_cloudwatch_log_group.test_inbox]
}

resource "aws_sns_topic_subscription" "test_inbox" {
  topic_arn = aws_sns_topic.test_inbox.arn
  protocol  = "lambda"
  endpoint  = aws_lambda_function.test_inbox.arn
}

resource "aws_lambda_permission" "test_inbox" {
  statement_id  = "AllowSnsInvoke"
  function_name = aws_lambda_function.test_inbox.function_name
  action        = "lambda:InvokeFunction"
  principal     = "sns.amazonaws.com"
  source_arn    = aws_sns_topic.test_inbox.arn
}
