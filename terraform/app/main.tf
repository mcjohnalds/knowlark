provider "aws" {
  default_tags {
    tags = {
      project   = "knowlark"
      workspace = terraform.workspace
    }
  }
}

data "aws_caller_identity" "current" {}

data "aws_partition" "current" {}

data "aws_region" "current" {}

data "aws_route53_zone" "main" {
  name = var.zone_name
}

data "aws_ses_active_receipt_rule_set" "main" {}

locals {
  account = data.aws_caller_identity.current.account_id
  region  = data.aws_region.current.region
  zone_id = data.aws_route53_zone.main.zone_id

  is_main = terraform.workspace == "main"

  prefix      = "knowlark-${terraform.workspace}"
  test_domain = "test.${var.domain}"

  mail_from_domain = "mail.${var.domain}"

  base_url     = "https://${var.domain}"
  from_address = "no-reply@${var.domain}"
  test_address = "test@${local.test_domain}"

  build_dir = "${path.module}/../../build"

  database = data.terraform_remote_state.database.outputs

  main_dsql = local.database.main_cluster_endpoint
  test_dsql = "${aws_dsql_cluster.test.identifier}.dsql.${local.region}.on.aws"

  validation = flatten(aws_acm_certificate.main[*].domain_validation_options)

  api_validation = flatten(
    aws_acm_certificate.api[*].domain_validation_options
  )

  api_endpoint = flatten(
    aws_apigatewayv2_domain_name.api[*].domain_name_configuration
  )

  dkim_tokens = aws_sesv2_email_identity.main.dkim_signing_attributes[0].tokens

  test_dkim_tokens = (
    aws_sesv2_email_identity.test.dkim_signing_attributes[0].tokens
  )

  cloudfront_zone_id = "Z2FDTNDATAQYW2"
}

data "terraform_remote_state" "database" {
  backend   = "s3"
  workspace = terraform.workspace

  config = {
    bucket = "knowlark-tfstate-${local.account}-${local.region}"
    key    = "database.tfstate"
    region = local.region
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

resource "aws_dsql_cluster" "test" {
  deletion_protection_enabled = false
}

ephemeral "aws_secretsmanager_random_password" "key" {
  password_length     = 64
  exclude_punctuation = true
}

resource "aws_secretsmanager_secret" "signing_key" {
  name_prefix             = "${local.prefix}-signing-key-"
  description             = "The HMAC key for tokens and sessions."
  recovery_window_in_days = local.is_main ? 30 : 0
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
    actions   = ["dsql:DbConnectAdmin"]
    resources = [local.database.main_cluster_arn]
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
        local.region,
        local.account,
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

locals {
  lambdas = {
    api = {
      timeout = 20

      environment = {
        BASE_URL              = local.base_url
        FROM_EMAIL_ADDRESS    = local.from_address
        ENABLE_INDEXING       = tostring(var.enable_indexing)
        SIGNING_KEY_SECRET_ID = aws_secretsmanager_secret.signing_key.arn
        DSQL_HOST             = local.main_dsql
      }
    }

    ops = {
      timeout     = 600
      environment = { DSQL_HOST = local.main_dsql }
    }
  }
}

resource "aws_cloudwatch_log_group" "lambda" {
  for_each          = local.lambdas
  name              = "/aws/lambda/${local.prefix}-${each.key}"
  retention_in_days = 90
}

resource "aws_s3_bucket" "build" {
  bucket        = "${local.prefix}-build-${local.account}-${local.region}"
  force_destroy = !local.is_main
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

resource "aws_apigatewayv2_api" "api" {
  name                         = local.prefix
  protocol_type                = "HTTP"
  disable_execute_api_endpoint = !local.is_main
}

resource "aws_apigatewayv2_integration" "api" {
  api_id                 = aws_apigatewayv2_api.api.id
  integration_type       = "AWS_PROXY"
  integration_uri        = aws_lambda_function.lambda["api"].invoke_arn
  payload_format_version = "2.0"
}

resource "aws_apigatewayv2_route" "api" {
  api_id    = aws_apigatewayv2_api.api.id
  route_key = "$default"
  target    = "integrations/${aws_apigatewayv2_integration.api.id}"
}

resource "aws_apigatewayv2_stage" "api" {
  api_id      = aws_apigatewayv2_api.api.id
  name        = "$default"
  auto_deploy = true
}

resource "aws_lambda_permission" "api_gateway" {
  statement_id  = "AllowApiGateway"
  function_name = aws_lambda_function.lambda["api"].function_name
  action        = "lambda:InvokeFunction"
  principal     = "apigateway.amazonaws.com"
  source_arn    = "${aws_apigatewayv2_api.api.execution_arn}/*/*"
}

resource "aws_acm_certificate" "api" {
  count = !local.is_main ? 1 : 0

  domain_name       = var.domain
  validation_method = "DNS"

  lifecycle {
    create_before_destroy = true
  }
}

resource "aws_route53_record" "api_certificate" {
  count = !local.is_main ? 1 : 0

  zone_id         = local.zone_id
  name            = local.api_validation[0].resource_record_name
  type            = local.api_validation[0].resource_record_type
  records         = [local.api_validation[0].resource_record_value]
  ttl             = 60
  allow_overwrite = true
}

resource "aws_acm_certificate_validation" "api" {
  count = !local.is_main ? 1 : 0

  certificate_arn = aws_acm_certificate.api[0].arn

  validation_record_fqdns = [
    for record in aws_route53_record.api_certificate : record.fqdn
  ]
}

resource "aws_apigatewayv2_domain_name" "api" {
  count = !local.is_main ? 1 : 0

  domain_name = var.domain

  domain_name_configuration {
    certificate_arn = aws_acm_certificate.api[0].arn
    endpoint_type   = "REGIONAL"
    security_policy = "TLS_1_2"
  }

  depends_on = [aws_acm_certificate_validation.api]
}

resource "aws_apigatewayv2_api_mapping" "api" {
  count = !local.is_main ? 1 : 0

  api_id      = aws_apigatewayv2_api.api.id
  domain_name = aws_apigatewayv2_domain_name.api[0].id
  stage       = aws_apigatewayv2_stage.api.id
}

resource "aws_route53_record" "api" {
  count = !local.is_main ? 1 : 0

  zone_id = local.zone_id
  name    = var.domain
  type    = "A"

  alias {
    name                   = local.api_endpoint[0].target_domain_name
    zone_id                = local.api_endpoint[0].hosted_zone_id
    evaluate_target_health = false
  }
}

resource "aws_acm_certificate" "main" {
  count = local.is_main ? 1 : 0

  region            = "us-east-1"
  domain_name       = var.domain
  validation_method = "DNS"

  lifecycle {
    create_before_destroy = true
  }
}

resource "aws_route53_record" "certificate" {
  count = local.is_main ? 1 : 0

  zone_id         = local.zone_id
  name            = local.validation[0].resource_record_name
  type            = local.validation[0].resource_record_type
  records         = [local.validation[0].resource_record_value]
  ttl             = 60
  allow_overwrite = true
}

resource "aws_acm_certificate_validation" "main" {
  count = local.is_main ? 1 : 0

  region          = "us-east-1"
  certificate_arn = aws_acm_certificate.main[0].arn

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

resource "aws_cloudfront_cache_policy" "main" {
  count = local.is_main ? 1 : 0

  name        = "${local.prefix}-main"
  min_ttl     = 0
  default_ttl = 0
  max_ttl     = 31536000

  parameters_in_cache_key_and_forwarded_to_origin {
    enable_accept_encoding_brotli = true
    enable_accept_encoding_gzip   = true

    cookies_config {
      cookie_behavior = "whitelist"

      cookies {
        items = ["__Host-knowlark-session"]
      }
    }

    headers_config {
      header_behavior = "none"
    }

    query_strings_config {
      query_string_behavior = "all"
    }
  }
}

resource "aws_cloudfront_distribution" "main" {
  count = local.is_main ? 1 : 0

  enabled         = true
  comment         = "Knowlark."
  http_version    = "http2and3"
  is_ipv6_enabled = true
  aliases         = [var.domain]

  origin {
    origin_id = "function"

    domain_name = format(
      "%s.execute-api.%s.amazonaws.com",
      aws_apigatewayv2_api.api.id,
      local.region,
    )

    custom_origin_config {
      http_port              = 80
      https_port             = 443
      origin_protocol_policy = "https-only"
      origin_ssl_protocols   = ["TLSv1.2"]
    }
  }

  ordered_cache_behavior {
    path_pattern           = "/mcp"
    target_origin_id       = "function"
    viewer_protocol_policy = "redirect-to-https"
    cached_methods         = ["GET", "HEAD"]
    cache_policy_id        = data.aws_cloudfront_cache_policy.disabled.id
    compress               = true

    allowed_methods = [
      "GET", "HEAD", "OPTIONS", "PUT", "POST", "PATCH", "DELETE",
    ]

    origin_request_policy_id = (
      data.aws_cloudfront_origin_request_policy.all_viewer.id
    )
  }

  default_cache_behavior {
    target_origin_id       = "function"
    viewer_protocol_policy = "redirect-to-https"
    cached_methods         = ["GET", "HEAD"]
    cache_policy_id        = aws_cloudfront_cache_policy.main[0].id
    compress               = true

    allowed_methods = [
      "GET", "HEAD", "OPTIONS", "PUT", "POST", "PATCH", "DELETE",
    ]

    origin_request_policy_id = (
      data.aws_cloudfront_origin_request_policy.all_viewer.id
    )
  }

  restrictions {
    geo_restriction {
      restriction_type = "none"
    }
  }

  viewer_certificate {
    acm_certificate_arn      = aws_acm_certificate.main[0].arn
    ssl_support_method       = "sni-only"
    minimum_protocol_version = "TLSv1.2_2021"
  }

  depends_on = [aws_acm_certificate_validation.main]

  lifecycle {
    prevent_destroy = true
  }
}

resource "aws_route53_record" "ipv4" {
  count = local.is_main ? 1 : 0

  zone_id = local.zone_id
  name    = var.domain
  type    = "A"

  alias {
    name                   = aws_cloudfront_distribution.main[0].domain_name
    zone_id                = local.cloudfront_zone_id
    evaluate_target_health = false
  }
}

resource "aws_route53_record" "ipv6" {
  count = local.is_main ? 1 : 0

  zone_id = local.zone_id
  name    = var.domain
  type    = "AAAA"

  alias {
    name                   = aws_cloudfront_distribution.main[0].domain_name
    zone_id                = local.cloudfront_zone_id
    evaluate_target_health = false
  }
}

resource "aws_sesv2_email_identity" "main" {
  email_identity = var.domain
}

resource "aws_route53_record" "dkim" {
  count = 3

  zone_id = local.zone_id
  name    = "${local.dkim_tokens[count.index]}._domainkey.${var.domain}"
  type    = "CNAME"
  ttl     = 300
  records = ["${local.dkim_tokens[count.index]}.dkim.amazonses.com"]
}

resource "aws_sesv2_email_identity_mail_from_attributes" "main" {
  email_identity         = aws_sesv2_email_identity.main.email_identity
  mail_from_domain       = local.mail_from_domain
  behavior_on_mx_failure = "USE_DEFAULT_VALUE"
}

resource "aws_route53_record" "mail_from" {
  zone_id = local.zone_id
  name    = local.mail_from_domain
  type    = "MX"
  ttl     = 300
  records = ["10 feedback-smtp.${local.region}.amazonses.com"]
}

resource "aws_route53_record" "mail_from_spf" {
  zone_id = local.zone_id
  name    = local.mail_from_domain
  type    = "TXT"
  ttl     = 300
  records = ["v=spf1 include:amazonses.com ~all"]
}

module "ses_alerts" {
  count = var.enable_ses_alerts ? 1 : 0

  source        = "./modules/ses_alerts"
  name          = local.prefix
  account       = local.account
  identity_name = aws_sesv2_email_identity.main.email_identity
  identity_arn  = aws_sesv2_email_identity.main.arn
}

resource "aws_sesv2_email_identity" "test" {
  email_identity = local.test_domain
}

resource "aws_route53_record" "test_dkim" {
  count = 3

  zone_id = local.zone_id

  name = format(
    "%s._domainkey.%s",
    local.test_dkim_tokens[count.index],
    local.test_domain
  )

  type    = "CNAME"
  ttl     = 300
  records = ["${local.test_dkim_tokens[count.index]}.dkim.amazonses.com"]
}

resource "aws_route53_record" "mail" {
  zone_id = local.zone_id
  name    = local.test_domain
  type    = "MX"
  ttl     = 300
  records = ["10 inbound-smtp.${local.region}.amazonaws.com"]
}

resource "aws_s3_bucket" "test" {
  bucket        = "${local.prefix}-test-${local.account}-${local.region}"
  force_destroy = !local.is_main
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
  block_public_policy     = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_lifecycle_configuration" "test" {
  bucket = aws_s3_bucket.test.id

  rule {
    id     = "expire-old-objects"
    status = "Enabled"

    filter {}

    expiration {
      days = 7
    }

    abort_incomplete_multipart_upload {
      days_after_initiation = 1
    }
  }
}

data "aws_iam_policy_document" "test_inbox" {
  statement {
    principals {
      type        = "Service"
      identifiers = ["ses.amazonaws.com"]
    }

    actions   = ["s3:PutObject"]
    resources = ["${aws_s3_bucket.test.arn}/mail/*"]

    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [local.account]
    }
  }
}

resource "aws_s3_bucket_policy" "test_inbox" {
  bucket = aws_s3_bucket.test.id
  policy = data.aws_iam_policy_document.test_inbox.json
}

resource "aws_ses_receipt_rule" "test_inbox" {
  name          = "${local.prefix}-test-inbox"
  rule_set_name = data.aws_ses_active_receipt_rule_set.main.rule_set_name
  enabled       = true
  scan_enabled  = false
  recipients    = [local.test_address]

  s3_action {
    bucket_name       = aws_s3_bucket.test.bucket
    object_key_prefix = "mail/"
    position          = 1
  }

  depends_on = [aws_s3_bucket_policy.test_inbox]
}
