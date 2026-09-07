variable "domain" {
  type = string
}

variable "enable_indexing" {
  type = bool
}

variable "reddit_token_secret_arn" {
  type    = string
  default = ""
}
