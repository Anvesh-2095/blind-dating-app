package com.blinddating.auth.token;

import java.time.Duration;

import org.springframework.boot.context.properties.ConfigurationProperties;
import org.springframework.boot.context.properties.bind.DefaultValue;

/**
 * Binds the "auth.*" properties. Spring's relaxed binding maps env vars such as
 * AUTH_PRIVATE_KEY_B64, AUTH_ISSUER and AUTH_ACCESS_TTL onto these fields.
 */
@ConfigurationProperties(prefix = "auth")
public record AuthProperties(
        String privateKeyB64,
        String privateKeyPath,
        String issuer,
        @DefaultValue("15m") Duration accessTtl)
{

    public AuthProperties
    {
        // fail at boot, like a missing key: a token with no issuer is not worth minting
        if (issuer == null || issuer.isBlank())
        {
            throw new IllegalArgumentException("AUTH_ISSUER must be set");
        }
        if (accessTtl.isZero() || accessTtl.isNegative())
        {
            throw new IllegalArgumentException("AUTH_ACCESS_TTL must be positive");
        }
    }
}
