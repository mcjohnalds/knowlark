moved {
  from = aws_acm_certificate.api[0]
  to   = module.api_gateway_domain[0].aws_acm_certificate.main
}

moved {
  from = aws_route53_record.api_certificate[0]
  to   = module.api_gateway_domain[0].aws_route53_record.certificate
}

moved {
  from = aws_acm_certificate_validation.api[0]
  to   = module.api_gateway_domain[0].aws_acm_certificate_validation.main
}

moved {
  from = aws_apigatewayv2_domain_name.api[0]
  to   = module.api_gateway_domain[0].aws_apigatewayv2_domain_name.main
}

moved {
  from = aws_apigatewayv2_api_mapping.api[0]
  to   = module.api_gateway_domain[0].aws_apigatewayv2_api_mapping.main
}

moved {
  from = aws_route53_record.api[0]
  to   = module.api_gateway_domain[0].aws_route53_record.main
}

moved {
  from = aws_acm_certificate.main[0]
  to   = module.cdn[0].aws_acm_certificate.main
}

moved {
  from = aws_route53_record.certificate[0]
  to   = module.cdn[0].aws_route53_record.certificate
}

moved {
  from = aws_acm_certificate_validation.main[0]
  to   = module.cdn[0].aws_acm_certificate_validation.main
}

moved {
  from = aws_cloudfront_cache_policy.main[0]
  to   = module.cdn[0].aws_cloudfront_cache_policy.main
}

moved {
  from = aws_cloudfront_distribution.main[0]
  to   = module.cdn[0].aws_cloudfront_distribution.main
}

moved {
  from = aws_route53_record.ipv4[0]
  to   = module.cdn[0].aws_route53_record.ipv4
}

moved {
  from = aws_route53_record.ipv6[0]
  to   = module.cdn[0].aws_route53_record.ipv6
}
