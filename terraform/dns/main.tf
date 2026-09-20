resource "aws_route53_zone" "main" {
  name = "knowlark.com"

  lifecycle {
    prevent_destroy = true
  }
}

resource "aws_route53_zone" "sandbox" {
  provider = aws.sandbox

  name = "sandbox.knowlark.com"

  lifecycle {
    prevent_destroy = true
  }
}

resource "aws_route53_record" "sandbox" {
  zone_id = aws_route53_zone.main.zone_id
  name    = "sandbox.knowlark.com"
  type    = "NS"
  ttl     = 300
  records = aws_route53_zone.sandbox.name_servers
}

resource "aws_route53_record" "mail" {
  zone_id = aws_route53_zone.main.zone_id
  name    = aws_route53_zone.main.name
  type    = "MX"
  ttl     = 300

  records = [
    "10 mx01.mail.icloud.com",
    "10 mx02.mail.icloud.com",
  ]
}

resource "aws_route53_record" "mail_verification" {
  zone_id = aws_route53_zone.main.zone_id
  name    = aws_route53_zone.main.name
  type    = "TXT"
  ttl     = 300

  records = [
    "apple-domain=ZUj9ciEFMkVSsyI6",
    "google-site-verification=nd4bkn1mjuom0p1atf6bqixDWS17N9Ta87XNY14LZ90",
    "v=spf1 include:icloud.com ~all",
  ]
}

resource "aws_route53_record" "mail_dkim" {
  zone_id = aws_route53_zone.main.zone_id
  name    = "sig1._domainkey.${aws_route53_zone.main.name}"
  type    = "CNAME"
  ttl     = 300
  records = ["sig1.dkim.knowlark.com.at.icloudmailadmin.com"]
}

resource "aws_route53_record" "mail_dmarc" {
  zone_id = aws_route53_zone.main.zone_id
  name    = "_dmarc.${aws_route53_zone.main.name}"
  type    = "TXT"
  ttl     = 300
  records = ["v=DMARC1; p=quarantine; rua=mailto:info@knowlark.com"]
}
