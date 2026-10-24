package com.blinddating.auth.ratelimit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;

import java.time.Duration;

import org.junit.jupiter.api.Test;
import org.springframework.mock.web.MockFilterChain;
import org.springframework.mock.web.MockHttpServletRequest;
import org.springframework.mock.web.MockHttpServletResponse;

class IpRateLimitFilterTest
{

    // login: 2 per minute, register: 1 per minute
    private final IpRateLimitFilter filter = new IpRateLimitFilter(
            new RateLimitProperties(2, 1, 10, Duration.ofMinutes(15)));

    private int send(String method, String uri, String ip) throws Exception
    {
        MockHttpServletRequest req = new MockHttpServletRequest(method, uri);
        req.setRemoteAddr(ip);
        MockHttpServletResponse res = new MockHttpServletResponse();
        filter.doFilter(req, res, new MockFilterChain());
        lastResponse = res;
        return res.getStatus();
    }

    private MockHttpServletResponse lastResponse;

    @Test
    void loginIsLimitedPerIp() throws Exception
    {
        assertEquals(200, send("POST", "/auth/login", "1.1.1.1"));
        assertEquals(200, send("POST", "/auth/login", "1.1.1.1"));
        assertEquals(429, send("POST", "/auth/login", "1.1.1.1"));
    }

    @Test
    void rejectionCarriesRetryAfterAndAJsonBody() throws Exception
    {
        send("POST", "/auth/login", "1.1.1.1");
        send("POST", "/auth/login", "1.1.1.1");
        send("POST", "/auth/login", "1.1.1.1");

        assertNotNull(lastResponse.getHeader("Retry-After"));
        assertEquals("{\"error\":\"too many requests\"}", lastResponse.getContentAsString());
    }

    @Test
    void differentIpsHaveSeparateBudgets() throws Exception
    {
        send("POST", "/auth/login", "1.1.1.1");
        send("POST", "/auth/login", "1.1.1.1");

        assertEquals(429, send("POST", "/auth/login", "1.1.1.1"));
        assertEquals(200, send("POST", "/auth/login", "2.2.2.2"));
    }

    @Test
    void loginAndRegisterHaveSeparateBudgets() throws Exception
    {
        assertEquals(200, send("POST", "/auth/register", "1.1.1.1"));
        assertEquals(429, send("POST", "/auth/register", "1.1.1.1"));
        assertEquals(200, send("POST", "/auth/login", "1.1.1.1"));
    }

    @Test
    void otherPathsAndMethodsAreNeverCounted() throws Exception
    {
        for (int i = 0; i < 20; i++)
        {
            assertEquals(200, send("GET", "/.well-known/jwks.json", "1.1.1.1"));
            assertEquals(200, send("GET", "/auth/login", "1.1.1.1"));
            assertEquals(200, send("POST", "/auth/refresh", "1.1.1.1"));
        }
    }

    @Test
    void allowedRequestsDoNotCarryRetryAfter() throws Exception
    {
        send("POST", "/auth/login", "1.1.1.1");

        assertNull(lastResponse.getHeader("Retry-After"));
    }
}
