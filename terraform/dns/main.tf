provider "aws" {
  default_tags {
    tags = {
      project = "knowlark"
    }
  }
}

provider "aws" {
  alias = "sandbox"

  assume_role {
    role_arn = "arn:aws:iam::409334765708:role/knowlark-ci"
  }

  default_tags {
    tags = {
      project = "knowlark"
    }
  }
}

import {
  to = aws_route53_zone.main
  id = "Z06238273EWI3VC6LDHSE"
}

resource "aws_route53_zone" "main" {
  name = "knowlark.com"
}

resource "aws_route53_zone" "sandbox" {
  provider = aws.sandbox

  name = "sandbox.knowlark.com"
}

resource "aws_route53_record" "sandbox" {
  zone_id = aws_route53_zone.main.zone_id
  name    = "sandbox.knowlark.com"
  type    = "NS"
  ttl     = 300
  records = aws_route53_zone.sandbox.name_servers
}
