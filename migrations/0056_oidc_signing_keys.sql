-- 自托管 OIDC Issuer 签名密钥持久化（RS256 私钥信封加密，支持双公钥平滑轮换）。
CREATE TABLE oidc_signing_keys (
  kid             text        PRIMARY KEY,
  alg             text        NOT NULL DEFAULT 'RS256' CHECK (alg IN ('RS256')),
  public_jwk      jsonb       NOT NULL,
  private_key_ct  bytea       NOT NULL,
  private_key_dek bytea       NOT NULL,
  state           text        NOT NULL CHECK (state IN ('active', 'retiring', 'retired')),
  created_at      timestamptz NOT NULL DEFAULT now(),
  rotated_at      timestamptz,
  expires_at      timestamptz
);

CREATE UNIQUE INDEX oidc_signing_keys_single_active
  ON oidc_signing_keys (state)
  WHERE state = 'active';
