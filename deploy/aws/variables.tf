variable "region" {
  type    = string
  default = "us-west-2"
}

variable "hostname" {
  type = string
  validation {
    condition     = can(regex("^[A-Za-z0-9.-]+\\.[A-Za-z]{2,}$", var.hostname))
    error_message = "Supply a public DNS hostname."
  }
}

variable "public_subnet_id" {
  type = string
}

variable "route53_zone_id" {
  type = string
}

variable "instance_type" {
  type    = string
  default = "t3.micro"
}

variable "state_size_gib" {
  type    = number
  default = 8
}

variable "restore_snapshot_id" {
  type    = string
  default = null
}

variable "image" {
  type = string
  validation {
    condition     = can(regex("^[0-9]+\\.dkr\\.ecr\\.[a-z0-9-]+\\.amazonaws\\.com/[a-z0-9._/-]+@sha256:[a-f0-9]{64}$", var.image))
    error_message = "Supply the private ECR image URL pinned to a SHA-256 digest."
  }
}

variable "ecr_repository_arn" {
  type = string
}

variable "google_secret_arn" {
  type = string
}

variable "signing_secret_arn" {
  type = string
}

variable "next_signing_secret_arn" {
  type    = string
  default = ""
}

variable "turn_shared_secret_arn" {
  type    = string
  default = ""
}

variable "secrets_kms_key_arns" {
  type    = list(string)
  default = []
}

variable "ice_urls" {
  type    = list(string)
  default = []
}
