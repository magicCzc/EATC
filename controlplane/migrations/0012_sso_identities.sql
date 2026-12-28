-- Migration 0012: SSO 身份绑定表（P2-4 OIDC 单点登录）
--
-- 目的：
--   存储控制面用户与 OIDC IdP 身份（subject）的绑定关系，
--   支持 JIT（Just-In-Time）自动开通：首次 SSO 登录时按
--   (issuer, subject) 查表，不存在则自动建号并绑定。
--
-- 设计要点：
--   1. (issuer, subject) 唯一——同一外部身份只能绑定一个用户；
--   2. user_id 外键级联删除——用户删除后身份绑定随之清理；
--   3. 保留 email/name 快照便于排障，以 IdP 最新返回为准（不强制一致）。

CREATE TABLE IF NOT EXISTS sso_identities (
    id          BIGSERIAL PRIMARY KEY,
    issuer      TEXT        NOT NULL,
    subject     TEXT        NOT NULL,
    user_id     BIGINT      NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    email       TEXT        NOT NULL DEFAULT '',
    display_name TEXT       NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_sso_identity UNIQUE (issuer, subject)
);

CREATE INDEX IF NOT EXISTS idx_sso_identities_user ON sso_identities(user_id);
