package auth

// KindReader is a user-minted e-reader token for KOReader sync (and OPDS):
// valid only on /kosync/* (and /opds/*), stored as sha256(md5hex(secret))
// because KOReader sends md5hex(secret) as its credential.
const KindReader = "reader"
