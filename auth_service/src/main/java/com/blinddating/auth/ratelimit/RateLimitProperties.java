package com.blinddating.auth.ratelimit;

import java.time.Duration;

import org.springframework.boot.context.properties.ConfigurationProperties;
import org.springframework.boot.context.properties.bind.DefaultValue;

@ConfigurationProperties(prefix = "auth.rate-limit")
public record RateLimitProperties(
        @DefaultValue("10") int loginPerIpPerMinute,
        @DefaultValue("5") int registerPerIpPerMinute,
        @DefaultValue("10") int loginFailuresPerEmail,
        @DefaultValue("15m") Duration loginFailureWindow)
{

    public RateLimitProperties
    {
        if (loginPerIpPerMinute < 1 || registerPerIpPerMinute < 1 || loginFailuresPerEmail < 1)
        {
            throw new IllegalArgumentException("auth.rate-limit limits must be at least 1");
        }
        if (loginFailureWindow.isZero() || loginFailureWindow.isNegative())
        {
            throw new IllegalArgumentException("auth.rate-limit.login-failure-window must be positive");
        }
    }
}
