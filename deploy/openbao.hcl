# OpenBao, the platform's KMS (local development). Data persists in the kms volume; the
# platform initializes and unseals it (see services/api/kms.go). In production it would
# auto-unseal through a cloud KMS and the platform would only get a scoped token.
storage "raft" {
  path    = "/openbao/file"
  node_id = "tarmac-kms"
}

listener "tcp" {
  address     = "0.0.0.0:8200"
  tls_disable = true
}

api_addr      = "http://127.0.0.1:8200"
cluster_addr  = "http://127.0.0.1:8201"
ui            = false
