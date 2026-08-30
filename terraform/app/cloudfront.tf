module "cdn" {
  count = var.enable_cdn ? 1 : 0

  source  = "./modules/cdn"
  name    = local.prefix
  domain  = var.domain
  zone_id = data.aws_route53_zone.main.zone_id

  enable_deletion_protection = var.enable_deletion_protection

  origin_domain_name = format(
    "%s.execute-api.%s.amazonaws.com",
    aws_apigatewayv2_api.api.id,
    data.aws_region.current.region,
  )
}
