resource "aws_apigatewayv2_api" "api" {
  name                         = local.prefix
  protocol_type                = "HTTP"
  disable_execute_api_endpoint = var.enable_api_gateway_domain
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

data "aws_acm_certificate" "wildcard" {
  count = var.enable_api_gateway_domain ? 1 : 0

  domain      = "*.${var.zone_name}"
  statuses    = ["ISSUED"]
  most_recent = true
}

module "api_gateway_domain" {
  count = var.enable_api_gateway_domain ? 1 : 0

  source          = "./modules/api_gateway_domain"
  domain          = var.domain
  certificate_arn = data.aws_acm_certificate.wildcard[0].arn
  zone_id         = data.aws_route53_zone.main.zone_id
  api_id          = aws_apigatewayv2_api.api.id
  stage_id        = aws_apigatewayv2_stage.api.id
}
