variable "domain" {
  type = string
}

variable "zone_name" {
  type = string
}

variable "enable_indexing" {
  type = bool
}

variable "enable_ses_alerts" {
  type    = bool
  default = false
}
