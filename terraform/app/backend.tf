terraform {
  backend "s3" {
    key          = "app.tfstate"
    use_lockfile = true
  }
}
