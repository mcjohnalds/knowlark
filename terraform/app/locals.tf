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

  dkim_tokens = sort(
    aws_sesv2_email_identity.main.dkim_signing_attributes[0].tokens
  )

  test_dkim_tokens = sort(
    aws_sesv2_email_identity.test.dkim_signing_attributes[0].tokens
  )

  cloudfront_zone_id = "Z2FDTNDATAQYW2"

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
