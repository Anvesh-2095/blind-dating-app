package com.blinddating.auth.ratelimit;

import com.blinddating.auth.ratelimit.FixedWindowLimiter.Verdict;
import com.github.benmanes.caffeine.cache.Ticker;

import jakarta.servlet.FilterChain;
import jakarta.servlet.ServletException;
import jakarta.servlet.http.HttpServletRequest;
import jakarta.servlet.http.HttpServletResponse;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.time.Duration;

import org.springframework.web.filter.OncePerRequestFilter;

/**
 * Caps POSTs to /auth/login and /auth/register per client IP. Runs before the body is
 * parsed or any password is hashed, so a flood costs almost nothing.
 *
 * Uses the TCP peer address. Behind a proxy that is the proxy's address, so deploy it
 * with a trusted-proxy setting (server.forward-headers-strategy) before relying on it.
 */
public class IpRateLimitFilter extends OncePerRequestFilter
{

    private static final long MAX_TRACKED_IPS = 100_000;

    private final FixedWindowLimiter login;
    private final FixedWindowLimiter register;

    public IpRateLimitFilter(RateLimitProperties props)
    {
        Ticker clock = Ticker.systemTicker();
        this.login = new FixedWindowLimiter(props.loginPerIpPerMinute(),
                Duration.ofMinutes(1), MAX_TRACKED_IPS, clock);
        this.register = new FixedWindowLimiter(props.registerPerIpPerMinute(),
                Duration.ofMinutes(1), MAX_TRACKED_IPS, clock);
    }

    @Override
    protected void doFilterInternal(HttpServletRequest request, HttpServletResponse response,
                                    FilterChain chain) throws ServletException, IOException
    {
        FixedWindowLimiter limiter = limiterFor(request);
        if (limiter != null)
        {
            Verdict v = limiter.hit(request.getRemoteAddr());
            if (!v.allowed())
            {
                reject(response, v.retryAfterSeconds());
                return;
            }
        }
        chain.doFilter(request, response);
    }

    private FixedWindowLimiter limiterFor(HttpServletRequest request)
    {
        if (!"POST".equals(request.getMethod()))
        {
            return null;
        }
        return switch (request.getRequestURI())
        {
            case "/auth/login" -> login;
            case "/auth/register" -> register;
            default -> null;
        };
    }

    private static void reject(HttpServletResponse response, long retryAfterSeconds)
            throws IOException
    {
        response.setStatus(429);
        response.setHeader("Retry-After", Long.toString(retryAfterSeconds));
        response.setContentType("application/json");
        response.setCharacterEncoding(StandardCharsets.UTF_8.name());
        response.getWriter().write("{\"error\":\"too many requests\"}");
    }
}
