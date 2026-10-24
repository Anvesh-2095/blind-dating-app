package com.blinddating.auth.account;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.blinddating.auth.config.PasswordConfig;
import com.blinddating.auth.ratelimit.LoginAttemptLimiter;
import com.blinddating.auth.ratelimit.RateLimitProperties;
import com.blinddating.auth.ratelimit.TooManyAttemptsException;
import com.blinddating.auth.store.User;
import com.blinddating.auth.token.AuthProperties;
import com.blinddating.auth.token.TokenService;
import com.nimbusds.jose.crypto.RSASSAVerifier;
import com.nimbusds.jose.jwk.RSAKey;
import com.nimbusds.jose.jwk.gen.RSAKeyGenerator;
import com.nimbusds.jwt.SignedJWT;

import java.time.Clock;
import java.time.Duration;
import java.util.concurrent.atomic.AtomicInteger;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.security.crypto.password.PasswordEncoder;

class LoginServiceTest
{

    private static final String PASSWORD = "correct horse battery";

    /** Real argon2, but counts how many times a password was checked. */
    static class CountingEncoder implements PasswordEncoder
    {
        private final PasswordEncoder real = new PasswordConfig().passwordEncoder();
        final AtomicInteger matchCalls = new AtomicInteger();

        @Override
        public String encode(CharSequence raw)
        {
            return real.encode(raw);
        }

        @Override
        public boolean matches(CharSequence raw, String encoded)
        {
            matchCalls.incrementAndGet();
            return real.matches(raw, encoded);
        }
    }

    private RegisterServiceTest.InMemoryUsers users;
    private CountingEncoder encoder;
    private RSAKey key;
    private LoginService login;
    private User registered;

    @BeforeEach
    void setUp() throws Exception
    {
        users = new RegisterServiceTest.InMemoryUsers();
        encoder = new CountingEncoder();
        key = new RSAKeyGenerator(2048).keyIDFromThumbprint(true).generate();
        AuthProperties props = new AuthProperties(null, null, "test-issuer", Duration.ofMinutes(15));
        // lockout after 3 failures, so the lockout tests stay short
        // frozen clock: the lockout window never expires mid-test, even if the machine sleeps
        LoginAttemptLimiter limiter = new LoginAttemptLimiter(
                new RateLimitProperties(10, 5, 3, Duration.ofMinutes(15)), () -> 0L);
        login = new LoginService(users, encoder, new TokenService(key, props, Clock.systemUTC()),
                props, limiter);

        registered = new RegisterService(users, encoder).register("Alice@Example.com", PASSWORD);
        encoder.matchCalls.set(0);
    }

    @Test
    void correctCredentialsYieldATokenForThatUser() throws Exception
    {
        LoginResult result = login.login("Alice@Example.com", PASSWORD);

        SignedJWT jwt = SignedJWT.parse(result.accessToken());
        assertTrue(jwt.verify(new RSASSAVerifier(key.toRSAPublicKey())));
        assertEquals(registered.id().toString(), jwt.getJWTClaimsSet().getSubject());
        assertEquals(900, result.expiresInSeconds());
    }

    @Test
    void emailMatchesIgnoringCase()
    {
        login.login("alice@EXAMPLE.com", PASSWORD);
    }

    @Test
    void wrongPasswordIsRejected()
    {
        assertThrows(InvalidCredentialsException.class,
                () -> login.login("Alice@Example.com", "not the password"));
    }

    @Test
    void unknownEmailIsRejected()
    {
        assertThrows(InvalidCredentialsException.class,
                () -> login.login("nobody@example.com", PASSWORD));
    }

    @Test
    void bothFailuresLookIdentical()
    {
        InvalidCredentialsException wrongPw = assertThrows(InvalidCredentialsException.class,
                () -> login.login("Alice@Example.com", "not the password"));
        InvalidCredentialsException noUser = assertThrows(InvalidCredentialsException.class,
                () -> login.login("nobody@example.com", PASSWORD));

        assertEquals(wrongPw.getMessage(), noUser.getMessage());
        assertEquals(wrongPw.getClass(), noUser.getClass());
    }

    @Test
    void unknownEmailStillPaysForOnePasswordCheck()
    {
        assertThrows(InvalidCredentialsException.class,
                () -> login.login("nobody@example.com", PASSWORD));

        // the timing defence: same hashing work as a real user, so latency leaks nothing
        assertEquals(1, encoder.matchCalls.get());
    }

    private void failLoginTimes(String email, int times)
    {
        for (int i = 0; i < times; i++)
        {
            assertThrows(InvalidCredentialsException.class, () -> login.login(email, "wrong password"));
        }
    }

    @Test
    void lockedAfterTooManyFailuresEvenWithTheRightPassword()
    {
        failLoginTimes("Alice@Example.com", 3);

        assertThrows(TooManyAttemptsException.class,
                () -> login.login("Alice@Example.com", PASSWORD));
    }

    @Test
    void lockedAttemptSkipsHashingEntirely()
    {
        failLoginTimes("Alice@Example.com", 3);
        encoder.matchCalls.set(0);

        assertThrows(TooManyAttemptsException.class,
                () -> login.login("Alice@Example.com", PASSWORD));

        assertEquals(0, encoder.matchCalls.get());
    }

    @Test
    void unknownEmailsLockOutTheSameWayAsRealOnes()
    {
        failLoginTimes("ghost@example.com", 3);

        assertThrows(TooManyAttemptsException.class,
                () -> login.login("ghost@example.com", PASSWORD));
    }

    @Test
    void lockoutIgnoresEmailCase()
    {
        failLoginTimes("alice@example.com", 3);

        assertThrows(TooManyAttemptsException.class,
                () -> login.login("ALICE@EXAMPLE.COM", PASSWORD));
    }

    @Test
    void lockoutDoesNotSpillOntoOtherEmails()
    {
        new RegisterService(users, encoder).register("bob@example.com", PASSWORD);
        failLoginTimes("Alice@Example.com", 3);

        login.login("bob@example.com", PASSWORD);
    }

    @Test
    void successClearsEarlierFailures()
    {
        failLoginTimes("Alice@Example.com", 2);
        login.login("Alice@Example.com", PASSWORD);

        // two more failures would be a lockout if the earlier two still counted
        failLoginTimes("Alice@Example.com", 2);
        login.login("Alice@Example.com", PASSWORD);
    }

    @Test
    void wrongPasswordPaysForExactlyOnePasswordCheckToo()
    {
        assertThrows(InvalidCredentialsException.class,
                () -> login.login("Alice@Example.com", "not the password"));

        assertEquals(1, encoder.matchCalls.get());
    }
}
