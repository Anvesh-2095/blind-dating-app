package com.blinddating.auth.ratelimit;

import com.github.benmanes.caffeine.cache.Cache;
import com.github.benmanes.caffeine.cache.Caffeine;
import com.github.benmanes.caffeine.cache.Ticker;

import java.time.Duration;
import java.util.concurrent.atomic.AtomicInteger;

/**
 * Allows up to {@code max} hits per key per window. A key's window starts at its
 * first hit and the entry disappears {@code window} later, which resets the count.
 * State is in this JVM only: a restart clears it, and several instances each count alone.
 */
public final class FixedWindowLimiter
{

    public record Verdict(boolean allowed, long retryAfterSeconds)
    {
        static final Verdict ALLOWED = new Verdict(true, 0);
    }

    private record Window(AtomicInteger count, long startNanos)
    {
    }

    private final Cache<String, Window> windows;
    private final int max;
    private final Duration window;
    private final Ticker ticker;

    public FixedWindowLimiter(int max, Duration window, long maxKeys, Ticker ticker)
    {
        this.max = max;
        this.window = window;
        this.ticker = ticker;
        this.windows = Caffeine.newBuilder()
                .expireAfterWrite(window)   // written once, at creation, so the window is fixed
                .maximumSize(maxKeys)       // bounds memory against floods of distinct keys
                .ticker(ticker)
                .build();
    }

    /** Counts one hit for the key; denied once the count passes {@code max}. */
    public Verdict hit(String key)
    {
        Window w = windows.get(key, k -> new Window(new AtomicInteger(), ticker.read()));
        int n = w.count().incrementAndGet();
        return n <= max ? Verdict.ALLOWED : denied(w);
    }

    /** Looks without counting: denied once {@code max} hits have already been recorded. */
    public Verdict peek(String key)
    {
        Window w = windows.getIfPresent(key);
        if (w == null || w.count().get() < max)
        {
            return Verdict.ALLOWED;
        }
        return denied(w);
    }

    public void reset(String key)
    {
        windows.invalidate(key);
    }

    private Verdict denied(Window w)
    {
        long remainingNanos = window.toNanos() - (ticker.read() - w.startNanos());
        long seconds = Math.max(1, (remainingNanos + 999_999_999L) / 1_000_000_000L);
        return new Verdict(false, seconds);
    }
}
