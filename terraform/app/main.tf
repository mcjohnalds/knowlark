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
  name = local.zone_name
}

data "aws_ses_active_receipt_rule_set" "main" {}

locals {
  account   = data.aws_caller_identity.current.account_id
  partition = data.aws_partition.current.partition
  region    = data.aws_region.current.region
  zone_id   = data.aws_route53_zone.main.zone_id

  inbox_rule_set = data.aws_ses_active_receipt_rule_set.main.rule_set_name

  is_main = terraform.workspace == "main"

  zone_name = "sandbox.adowen.com"

  prefix = "knowlark-${terraform.workspace}"
  domain = "${terraform.workspace}.knowlark.${local.zone_name}"

  enable_cloudfront    = local.is_main
  enable_api_gateway   = !local.is_main
  enable_force_destroy = !local.is_main
  secret_recovery_days = local.is_main ? 30 : 0
  enable_indexing      = false

  base_url     = "https://${local.domain}"
  from_address = "no-reply@${local.domain}"
  test_address = "test@${local.domain}"

  build_dir = "${path.module}/../../build"

  main_dsql = "${aws_dsql_cluster.main.identifier}.dsql.${local.region}.on.aws"
  test_dsql = "${aws_dsql_cluster.test.identifier}.dsql.${local.region}.on.aws"

  signing_key = ephemeral.aws_secretsmanager_random_password.key.random_password

  validation = flatten(aws_acm_certificate.main[*].domain_validation_options)

  api_validation = flatten(
    aws_acm_certificate.api[*].domain_validation_options
  )

  api_endpoint = flatten(
    aws_apigatewayv2_domain_name.api[*].domain_name_configuration
  )

  dkim_tokens = aws_sesv2_email_identity.main.dkim_signing_attributes[0].tokens

  cloudfront_zone_id = "Z2FDTNDATAQYW2"

  edge_log_group = "/aws/lambda/us-east-1.${local.prefix}-edge"

  edge_log_regions = [
    "ap-northeast-1",
    "ap-northeast-2",
    "ap-northeast-3",
    "ap-south-1",
    "ap-southeast-1",
    "ap-southeast-2",
    "ca-central-1",
    "eu-central-1",
    "eu-north-1",
    "eu-west-1",
    "eu-west-2",
    "eu-west-3",
    "sa-east-1",
    "us-east-1",
    "us-east-2",
    "us-west-1",
    "us-west-2",
  ]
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
  name_prefix             = "${local.prefix}-signing-key-"
  description             = "The HMAC key for tokens and sessions."
  recovery_window_in_days = local.secret_recovery_days
}

resource "aws_secretsmanager_secret_version" "signing_key" {
  secret_id                = aws_secretsmanager_secret.signing_key.id
  secret_string_wo         = local.signing_key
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
    resources = [aws_dsql_cluster.main.arn]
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
      "arn:${local.partition}:ses:${local.region}:${local.account}:identity/*",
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
      timeout = 10

      environment = {
        BASE_URL              = local.base_url
        FROM_EMAIL_ADDRESS    = local.from_address
        ENABLE_INDEXING       = tostring(local.enable_indexing)
        SIGNING_KEY_SECRET_ID = aws_secretsmanager_secret.signing_key.arn
        DSQL_HOST             = local.main_dsql
      }
    }

    ops = {
      timeout     = 600
      environment = { DSQL_HOST = local.main_dsql }
    }

    inbox = {
      timeout     = 10
      environment = {}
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
  force_destroy = local.enable_force_destroy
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

resource "aws_lambda_function_url" "api" {
  function_name      = aws_lambda_function.lambda["api"].function_name
  authorization_type = "AWS_IAM"
  invoke_mode        = "BUFFERED"
}

resource "aws_apigatewayv2_api" "api" {
  count = local.enable_api_gateway ? 1 : 0

  name                         = local.prefix
  protocol_type                = "HTTP"
  disable_execute_api_endpoint = true
}

resource "aws_apigatewayv2_integration" "api" {
  count = local.enable_api_gateway ? 1 : 0

  api_id                 = aws_apigatewayv2_api.api[0].id
  integration_type       = "AWS_PROXY"
  integration_uri        = aws_lambda_function.lambda["api"].invoke_arn
  payload_format_version = "2.0"
}

resource "aws_apigatewayv2_route" "api" {
  count = local.enable_api_gateway ? 1 : 0

  api_id    = aws_apigatewayv2_api.api[0].id
  route_key = "$default"
  target    = "integrations/${aws_apigatewayv2_integration.api[0].id}"
}

resource "aws_apigatewayv2_stage" "api" {
  count = local.enable_api_gateway ? 1 : 0

  api_id      = aws_apigatewayv2_api.api[0].id
  name        = "$default"
  auto_deploy = true
}

resource "aws_lambda_permission" "api_gateway" {
  count = local.enable_api_gateway ? 1 : 0

  statement_id  = "AllowApiGateway"
  function_name = aws_lambda_function.lambda["api"].function_name
  action        = "lambda:InvokeFunction"
  principal     = "apigateway.amazonaws.com"
  source_arn    = "${aws_apigatewayv2_api.api[0].execution_arn}/*/*"
}

resource "aws_acm_certificate" "api" {
  count = local.enable_api_gateway ? 1 : 0

  domain_name       = local.domain
  validation_method = "DNS"

  lifecycle {
    create_before_destroy = true
  }
}

resource "aws_route53_record" "api_certificate" {
  count = local.enable_api_gateway ? 1 : 0

  zone_id         = local.zone_id
  name            = local.api_validation[0].resource_record_name
  type            = local.api_validation[0].resource_record_type
  records         = [local.api_validation[0].resource_record_value]
  ttl             = 60
  allow_overwrite = true
}

resource "aws_acm_certificate_validation" "api" {
  count = local.enable_api_gateway ? 1 : 0

  certificate_arn = aws_acm_certificate.api[0].arn

  validation_record_fqdns = [
    for record in aws_route53_record.api_certificate : record.fqdn
  ]
}

resource "aws_apigatewayv2_domain_name" "api" {
  count = local.enable_api_gateway ? 1 : 0

  domain_name = local.domain

  domain_name_configuration {
    certificate_arn = aws_acm_certificate.api[0].arn
    endpoint_type   = "REGIONAL"
    security_policy = "TLS_1_2"
  }

  depends_on = [aws_acm_certificate_validation.api]
}

resource "aws_apigatewayv2_api_mapping" "api" {
  count = local.enable_api_gateway ? 1 : 0

  api_id      = aws_apigatewayv2_api.api[0].id
  domain_name = aws_apigatewayv2_domain_name.api[0].id
  stage       = aws_apigatewayv2_stage.api[0].id
}

resource "aws_route53_record" "api" {
  count = local.enable_api_gateway ? 1 : 0

  zone_id = local.zone_id
  name    = local.domain
  type    = "A"

  alias {
    name                   = local.api_endpoint[0].target_domain_name
    zone_id                = local.api_endpoint[0].hosted_zone_id
    evaluate_target_health = false
  }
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
  count = local.enable_cloudfront ? 1 : 0

  name_prefix        = "${local.prefix}-edge-"
  assume_role_policy = data.aws_iam_policy_document.edge_assume_role.json
}

resource "aws_iam_role_policy_attachment" "edge_basic" {
  count = local.enable_cloudfront ? 1 : 0

  role       = aws_iam_role.edge[0].name
  policy_arn = data.aws_iam_policy.basic_execution.arn
}

data "archive_file" "edge" {
  type        = "zip"
  source_file = "${path.module}/../../edge/index.js"
  output_path = "${path.module}/../../build/edge.zip"
}

resource "aws_lambda_function" "edge" {
  count = local.enable_cloudfront ? 1 : 0

  region           = "us-east-1"
  function_name    = "${local.prefix}-edge"
  runtime          = "nodejs22.x"
  handler          = "index.handler"
  role             = aws_iam_role.edge[0].arn
  timeout          = 5
  memory_size      = 128
  filename         = data.archive_file.edge.output_path
  source_code_hash = data.archive_file.edge.output_base64sha256
  publish          = true
}

resource "aws_cloudwatch_log_group" "edge" {
  for_each = local.enable_cloudfront ? toset(local.edge_log_regions) : toset([])

  region            = each.value
  name              = local.edge_log_group
  retention_in_days = 30
}

resource "aws_acm_certificate" "main" {
  count = local.enable_cloudfront ? 1 : 0

  region            = "us-east-1"
  domain_name       = local.domain
  validation_method = "DNS"

  lifecycle {
    create_before_destroy = true
  }
}

resource "aws_route53_record" "certificate" {
  count = local.enable_cloudfront ? 1 : 0

  zone_id         = local.zone_id
  name            = local.validation[0].resource_record_name
  type            = local.validation[0].resource_record_type
  records         = [local.validation[0].resource_record_value]
  ttl             = 60
  allow_overwrite = true
}

resource "aws_acm_certificate_validation" "main" {
  count = local.enable_cloudfront ? 1 : 0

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
  count = local.enable_cloudfront ? 1 : 0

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

resource "aws_cloudfront_origin_access_control" "api" {
  count = local.enable_cloudfront ? 1 : 0

  name                              = "${local.prefix}-api"
  origin_access_control_origin_type = "lambda"
  signing_behavior                  = "always"
  signing_protocol                  = "sigv4"
}

resource "aws_cloudfront_distribution" "main" {
  count = local.enable_cloudfront ? 1 : 0

  enabled         = true
  comment         = "Knowlark."
  http_version    = "http2and3"
  is_ipv6_enabled = true
  aliases         = [local.domain]

  origin {
    origin_id                = "function"
    origin_access_control_id = aws_cloudfront_origin_access_control.api[0].id

    domain_name = format(
      "%s.lambda-url.%s.on.aws",
      aws_lambda_function_url.api.url_id,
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

    lambda_function_association {
      event_type   = "origin-request"
      include_body = true
      lambda_arn   = aws_lambda_function.edge[0].qualified_arn
    }

    lambda_function_association {
      event_type = "origin-response"
      lambda_arn = aws_lambda_function.edge[0].qualified_arn
    }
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

    lambda_function_association {
      event_type   = "origin-request"
      include_body = true
      lambda_arn   = aws_lambda_function.edge[0].qualified_arn
    }

    lambda_function_association {
      event_type = "origin-response"
      lambda_arn = aws_lambda_function.edge[0].qualified_arn
    }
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
}

resource "aws_lambda_permission" "api_url" {
  count = local.enable_cloudfront ? 1 : 0

  statement_id           = "AllowCloudFrontUrl"
  function_name          = aws_lambda_function.lambda["api"].function_name
  action                 = "lambda:InvokeFunctionUrl"
  principal              = "cloudfront.amazonaws.com"
  function_url_auth_type = "AWS_IAM"
  source_arn             = aws_cloudfront_distribution.main[0].arn
}

resource "aws_lambda_permission" "api_invoke" {
  count = local.enable_cloudfront ? 1 : 0

  statement_id             = "AllowCloudFrontInvoke"
  function_name            = aws_lambda_function.lambda["api"].function_name
  action                   = "lambda:InvokeFunction"
  principal                = "cloudfront.amazonaws.com"
  invoked_via_function_url = true
  source_arn               = aws_cloudfront_distribution.main[0].arn
}

resource "aws_route53_record" "ipv4" {
  count = local.enable_cloudfront ? 1 : 0

  zone_id = local.zone_id
  name    = local.domain
  type    = "A"

  alias {
    name                   = aws_cloudfront_distribution.main[0].domain_name
    zone_id                = local.cloudfront_zone_id
    evaluate_target_health = false
  }
}

resource "aws_route53_record" "ipv6" {
  count = local.enable_cloudfront ? 1 : 0

  zone_id = local.zone_id
  name    = local.domain
  type    = "AAAA"

  alias {
    name                   = aws_cloudfront_distribution.main[0].domain_name
    zone_id                = local.cloudfront_zone_id
    evaluate_target_health = false
  }
}

resource "aws_sesv2_email_identity" "main" {
  email_identity = local.domain
}

resource "aws_route53_record" "dkim" {
  count = 3

  zone_id = local.zone_id
  name    = "${local.dkim_tokens[count.index]}._domainkey.${local.domain}"
  type    = "CNAME"
  ttl     = 300
  records = ["${local.dkim_tokens[count.index]}.dkim.amazonses.com"]
}

resource "aws_route53_record" "mail" {
  zone_id = local.zone_id
  name    = local.domain
  type    = "MX"
  ttl     = 300
  records = ["10 inbound-smtp.${local.region}.amazonaws.com"]
}

resource "aws_s3_bucket" "test" {
  bucket        = "${local.prefix}-test-${local.account}-${local.region}"
  force_destroy = local.enable_force_destroy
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

resource "aws_sns_topic" "test_inbox" {
  name = "${local.prefix}-test-inbox"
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

resource "aws_ses_receipt_rule" "test_inbox" {
  name          = "${local.prefix}-test-inbox"
  rule_set_name = local.inbox_rule_set
  enabled       = true
  scan_enabled  = false
  recipients    = [local.test_address]

  sns_action {
    topic_arn = aws_sns_topic.test_inbox.arn
    position  = 1
  }

  depends_on = [aws_sns_topic_policy.test_inbox]
}

resource "aws_sns_topic_subscription" "test_inbox" {
  topic_arn = aws_sns_topic.test_inbox.arn
  protocol  = "lambda"
  endpoint  = aws_lambda_function.lambda["inbox"].arn
}

resource "aws_lambda_permission" "test_inbox" {
  statement_id  = "AllowSnsInvoke"
  function_name = aws_lambda_function.lambda["inbox"].function_name
  action        = "lambda:InvokeFunction"
  principal     = "sns.amazonaws.com"
  source_arn    = aws_sns_topic.test_inbox.arn
}
