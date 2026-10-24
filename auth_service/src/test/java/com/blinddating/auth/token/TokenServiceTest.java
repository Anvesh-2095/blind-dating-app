package com.blinddating.auth.token;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotEquals;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.nimbusds.jose.JWSAlgorithm;
import com.nimbusds.jose.crypto.RSASSAVerifier;
import com.nimbusds.jose.jwk.RSAKey;
import com.nimbusds.jose.jwk.gen.RSAKeyGenerator;
import com.nimbusds.jwt.JWTClaimsSet;
import com.nimbusds.jwt.SignedJWT;

import java.time.Clock;
import java.time.Duration;
import java.time.Instant;
import java.time.ZoneOffset;
import java.util.UUID;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;

class TokenServiceTest
{

    private static final Instant NOW = Instant.parse("2026-10-03T12:00:00Z");

    private RSAKey key;
    private TokenService service;

    @BeforeEach
    void setUp() throws Exception
    {
        key = new RSAKeyGenerator(2048).keyIDFromThumbprint(true).generate();
        service = new TokenService(key,
                new AuthProperties(null, null, "test-issuer", Duration.ofMinutes(15)),
                Clock.fixed(NOW, ZoneOffset.UTC));
    }

    private SignedJWT parse(String token) throws Exception
    {
        return SignedJWT.parse(token);
    }

    @Test
    void signatureVerifiesAgainstThePublicKey() throws Exception
    {
        SignedJWT jwt = parse(service.issueAccessToken(UUID.randomUUID()));

        assertTrue(jwt.verify(new RSASSAVerifier(key.toRSAPublicKey())));
    }

    @Test
    void anotherKeyCannotVerifyIt() throws Exception
    {
        RSAKey other = new RSAKeyGenerator(2048).generate();
        SignedJWT jwt = parse(service.issueAccessToken(UUID.randomUUID()));

        assertFalse(jwt.verify(new RSASSAVerifier(other.toRSAPublicKey())));
    }

    @Test
    void headerIsRs256WithTheKeyId() throws Exception
    {
        SignedJWT jwt = parse(service.issueAccessToken(UUID.randomUUID()));

        assertEquals(JWSAlgorithm.RS256, jwt.getHeader().getAlgorithm());
        assertEquals(key.getKeyID(), jwt.getHeader().getKeyID());
    }

    @Test
    void claimsCarrySubjectIssuerAndExpiry() throws Exception
    {
        UUID user = UUID.randomUUID();
        JWTClaimsSet c = parse(service.issueAccessToken(user)).getJWTClaimsSet();

        assertEquals(user.toString(), c.getSubject());
        assertEquals("test-issuer", c.getIssuer());
        assertEquals(NOW, c.getIssueTime().toInstant());
        assertEquals(NOW.plus(Duration.ofMinutes(15)), c.getExpirationTime().toInstant());
    }

    @Test
    void eachTokenGetsADistinctJti() throws Exception
    {
        UUID user = UUID.randomUUID();
        String a = parse(service.issueAccessToken(user)).getJWTClaimsSet().getJWTID();
        String b = parse(service.issueAccessToken(user)).getJWTClaimsSet().getJWTID();

        assertNotEquals(a, b);
    }

    @Test
    void tamperedPayloadFailsVerification() throws Exception
    {
        String[] parts = service.issueAccessToken(UUID.randomUUID()).split("\\.");
        String forgedPayload = java.util.Base64.getUrlEncoder().withoutPadding()
                .encodeToString(("{\"sub\":\"" + UUID.randomUUID() + "\"}").getBytes());
        SignedJWT forged = parse(parts[0] + "." + forgedPayload + "." + parts[2]);

        assertFalse(forged.verify(new RSASSAVerifier(key.toRSAPublicKey())));
    }
}
