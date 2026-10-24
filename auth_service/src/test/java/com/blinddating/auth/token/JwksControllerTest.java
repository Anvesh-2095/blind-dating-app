package com.blinddating.auth.token;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertTrue;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.header;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import com.blinddating.auth.config.SecurityConfig;
import com.nimbusds.jose.crypto.RSASSAVerifier;
import com.nimbusds.jose.jwk.JWK;
import com.nimbusds.jose.jwk.JWKSet;
import com.nimbusds.jose.jwk.RSAKey;
import com.nimbusds.jose.jwk.gen.RSAKeyGenerator;
import com.nimbusds.jwt.SignedJWT;

import java.time.Clock;
import java.time.Duration;
import java.util.UUID;

import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.autoconfigure.web.servlet.WebMvcTest;
import org.springframework.boot.test.context.TestConfiguration;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Import;
import org.springframework.test.web.servlet.MockMvc;

@WebMvcTest(JwksController.class)
@Import({SecurityConfig.class, JwksControllerTest.TestKey.class})
class JwksControllerTest
{

    @TestConfiguration
    static class TestKey
    {
        @Bean
        RSAKey signingKey() throws Exception
        {
            return new RSAKeyGenerator(2048).keyIDFromThumbprint(true).generate();
        }
    }

    @Autowired
    MockMvc mvc;

    @Autowired
    RSAKey signingKey;

    @Test
    void servesPublicKeyWithoutAuthentication() throws Exception
    {
        mvc.perform(get("/.well-known/jwks.json"))
                .andExpect(status().isOk())
                .andExpect(jsonPath("$.keys.length()").value(1))
                .andExpect(jsonPath("$.keys[0].kty").value("RSA"))
                .andExpect(jsonPath("$.keys[0].kid").value(signingKey.getKeyID()))
                .andExpect(jsonPath("$.keys[0].d").doesNotExist())
                .andExpect(jsonPath("$.keys[0].p").doesNotExist())
                .andExpect(jsonPath("$.keys[0].q").doesNotExist());
    }

    @Test
    void isCacheableForTenMinutes() throws Exception
    {
        mvc.perform(get("/.well-known/jwks.json"))
                .andExpect(header().string("Cache-Control", "max-age=600, public"));
    }

    @Test
    void everyOtherRouteIsDenied() throws Exception
    {
        mvc.perform(get("/anything-else")).andExpect(status().isForbidden());
        mvc.perform(post("/auth/refresh")).andExpect(status().isForbidden());
    }

    @Test
    void aConsumerCanVerifyAnIssuedTokenUsingOnlyTheServedJwks() throws Exception
    {
        TokenService tokens = new TokenService(signingKey,
                new AuthProperties(null, null, "test-issuer", Duration.ofMinutes(15)),
                Clock.systemUTC());
        SignedJWT jwt = SignedJWT.parse(tokens.issueAccessToken(UUID.randomUUID()));

        String body = mvc.perform(get("/.well-known/jwks.json"))
                .andReturn().getResponse().getContentAsString();
        JWK match = JWKSet.parse(body).getKeyByKeyId(jwt.getHeader().getKeyID());

        assertNotNull(match);
        assertFalse(match.isPrivate());
        assertTrue(jwt.verify(new RSASSAVerifier(match.toRSAKey().toRSAPublicKey())));
        assertEquals("test-issuer", jwt.getJWTClaimsSet().getIssuer());
    }
}
