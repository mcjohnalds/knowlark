terraform {
  backend "s3" {
    key          = "dns.tfstate"
    use_lockfile = true
  }
}
