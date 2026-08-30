locals {
  endpoint = aws_apigatewayv2_domain_name.main.domain_name_configuration[0]
}

resource "aws_apigatewayv2_domain_name" "main" {
  domain_name = var.domain

  domain_name_configuration {
    certificate_arn = var.certificate_arn
    endpoint_type   = "REGIONAL"
    security_policy = "TLS_1_2"
  }
}

resource "aws_apigatewayv2_api_mapping" "main" {
  api_id      = var.api_id
  domain_name = aws_apigatewayv2_domain_name.main.id
  stage       = var.stage_id
}

resource "aws_route53_record" "main" {
  zone_id = var.zone_id
  name    = var.domain
  type    = "A"

  alias {
    name                   = local.endpoint.target_domain_name
    zone_id                = local.endpoint.hosted_zone_id
    evaluate_target_health = false
  }
}
