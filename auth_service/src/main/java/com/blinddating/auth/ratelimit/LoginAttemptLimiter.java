package com.blinddating.auth.ratelimit;

import com.blinddating.auth.ratelimit.FixedWindowLimiter.Verdict;
import com.github.benmanes.caffeine.cache.Ticker;

import java.util.Locale;

import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.stereotype.Component;

/**
 * Limits failed logins per email. The key is the typed email whether or not an account
 * exists, so a lockout looks the same for real and made-up addresses.
 */
@Component
public class LoginAttemptLimiter
{

    private static final long MAX_TRACKED_EMAILS = 100_000;

    private final FixedWindowLimiter failures;

    // two constructors, so Spring needs to be told which one to use
    @Autowired
    public LoginAttemptLimiter(RateLimitProperties props)
    {
        this(props, Ticker.systemTicker());
    }

    /** Tests pass a fake ticker so lockouts never depend on the wall clock. */
    public LoginAttemptLimiter(RateLimitProperties props, Ticker ticker)
    {
        this.failures = new FixedWindowLimiter(props.loginFailuresPerEmail(),
                props.loginFailureWindow(), MAX_TRACKED_EMAILS, ticker);
    }

    /** @throws TooManyAttemptsException if this email has used up its failures */
    public void ensureAllowed(String email)
    {
        Verdict v = failures.peek(key(email));
        if (!v.allowed())
        {
            throw new TooManyAttemptsException(v.retryAfterSeconds());
        }
    }

    public void recordFailure(String email)
    {
        failures.hit(key(email));
    }

    public void recordSuccess(String email)
    {
        failures.reset(key(email));
    }

    // same normalisation as the database's lower(email) index
    private static String key(String email)
    {
        return email.strip().toLowerCase(Locale.ROOT);
    }
}
