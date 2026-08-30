locals {
  sandbox_validation = tolist(
    aws_acm_certificate.sandbox.domain_validation_options
  )[0]
}
