package com.blinddating.auth.ratelimit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.github.benmanes.caffeine.cache.Ticker;

import java.time.Duration;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicLong;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;

class FixedWindowLimiterTest
{

    private final AtomicLong nanos = new AtomicLong();
    private final Ticker ticker = nanos::get;
    private FixedWindowLimiter limiter;

    @BeforeEach
    void setUp()
    {
        limiter = new FixedWindowLimiter(3, Duration.ofSeconds(60), 1000, ticker);
    }

    private void advanceSeconds(long s)
    {
        nanos.addAndGet(TimeUnit.SECONDS.toNanos(s));
    }

    @Test
    void allowsUpToMaxThenDenies()
    {
        assertTrue(limiter.hit("k").allowed());
        assertTrue(limiter.hit("k").allowed());
        assertTrue(limiter.hit("k").allowed());
        assertFalse(limiter.hit("k").allowed());
    }

    @Test
    void retryAfterCountsDownTheRemainingWindow()
    {
        for (int i = 0; i < 3; i++)
        {
            limiter.hit("k");
        }
        advanceSeconds(20);

        assertEquals(40, limiter.hit("k").retryAfterSeconds());
    }

    @Test
    void windowExpiryAllowsAgain()
    {
        for (int i = 0; i < 4; i++)
        {
            limiter.hit("k");
        }
        assertFalse(limiter.hit("k").allowed());

        advanceSeconds(61);

        assertTrue(limiter.hit("k").allowed());
    }

    @Test
    void keysAreCountedIndependently()
    {
        for (int i = 0; i < 4; i++)
        {
            limiter.hit("a");
        }

        assertFalse(limiter.hit("a").allowed());
        assertTrue(limiter.hit("b").allowed());
    }

    @Test
    void peekNeverCounts()
    {
        for (int i = 0; i < 10; i++)
        {
            assertTrue(limiter.peek("k").allowed());
        }
        assertTrue(limiter.hit("k").allowed());
    }

    @Test
    void peekDeniesOnceMaxHitsAreRecorded()
    {
        limiter.hit("k");
        limiter.hit("k");
        assertTrue(limiter.peek("k").allowed());

        limiter.hit("k");

        assertFalse(limiter.peek("k").allowed());
    }

    @Test
    void resetClearsTheCount()
    {
        for (int i = 0; i < 3; i++)
        {
            limiter.hit("k");
        }
        assertFalse(limiter.peek("k").allowed());

        limiter.reset("k");

        assertTrue(limiter.peek("k").allowed());
    }
}
