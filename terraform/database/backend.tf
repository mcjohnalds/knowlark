terraform {
  backend "s3" {
    key          = "database.tfstate"
    use_lockfile = true
  }
}
