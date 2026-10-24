package com.blinddating.auth.ratelimit;

public class TooManyAttemptsException extends RuntimeException
{

    private final long retryAfterSeconds;

    public TooManyAttemptsException(long retryAfterSeconds)
    {
        super("too many attempts");
        this.retryAfterSeconds = retryAfterSeconds;
    }

    public long retryAfterSeconds()
    {
        return retryAfterSeconds;
    }
}
