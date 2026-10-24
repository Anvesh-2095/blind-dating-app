package com.blinddating.auth.token;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.nimbusds.jose.jwk.RSAKey;

import java.nio.file.Files;
import java.nio.file.Path;
import java.security.KeyPairGenerator;
import java.util.Base64;

import java.time.Duration;
import java.util.Map;

import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;
import org.springframework.boot.context.annotation.UserConfigurations;
import org.springframework.boot.test.context.runner.ApplicationContextRunner;
import org.springframework.core.env.SystemEnvironmentPropertySource;

class TokenConfigTest
{

    private final ApplicationContextRunner runner = new ApplicationContextRunner()
            .withConfiguration(UserConfigurations.of(TokenConfig.class))
            .withPropertyValues("auth.issuer=test-issuer");

    private static String pem() throws Exception
    {
        KeyPairGenerator gen = KeyPairGenerator.getInstance("RSA");
        gen.initialize(2048);
        String b64 = Base64.getMimeEncoder(64, "\n".getBytes())
                .encodeToString(gen.generateKeyPair().getPrivate().getEncoded());
        return "-----BEGIN PRIVATE KEY-----\n" + b64 + "\n-----END PRIVATE KEY-----\n";
    }

    @Test
    void bindsKeyFromEnvStyleProperty() throws Exception
    {
        String b64 = Base64.getEncoder().encodeToString(pem().getBytes());

        // a SystemEnvironmentPropertySource is what gives UPPER_SNAKE names relaxed binding
        runner.withInitializer(ctx -> ctx.getEnvironment().getPropertySources().addFirst(
                new SystemEnvironmentPropertySource("test-env",
                        Map.of("AUTH_PRIVATE_KEY_B64", b64)))).run(ctx ->
        {
            assertTrue(ctx.getBean(RSAKey.class).isPrivate());
        });
    }

    @Test
    void bindsKeyFromPathProperty(@TempDir Path dir) throws Exception
    {
        Path file = dir.resolve("key.pem");
        Files.writeString(file, pem());

        runner.withPropertyValues("auth.private-key-path=" + file).run(ctx ->
        {
            assertTrue(ctx.getBean(RSAKey.class).isPrivate());
        });
    }

    @Test
    void envBeatsPath(@TempDir Path dir) throws Exception
    {
        String envPem = pem();
        Path file = dir.resolve("key.pem");
        Files.writeString(file, pem());
        String b64 = Base64.getEncoder().encodeToString(envPem.getBytes());

        runner.withPropertyValues("auth.private-key-b64=" + b64,
                "auth.private-key-path=" + file).run(ctx ->
        {
            assertEquals(RsaKeyProvider.parsePem(envPem).getKeyID(),
                    ctx.getBean(RSAKey.class).getKeyID());
        });
    }

    @Test
    void accessTtlDefaultsTo15MinutesAndIsOverridable() throws Exception
    {
        String b64 = Base64.getEncoder().encodeToString(pem().getBytes());
        ApplicationContextRunner withKey = runner.withPropertyValues("auth.private-key-b64=" + b64);

        withKey.run(ctx -> assertEquals(Duration.ofMinutes(15),
                ctx.getBean(AuthProperties.class).accessTtl()));
        withKey.withPropertyValues("auth.access-ttl=5m").run(ctx -> assertEquals(
                Duration.ofMinutes(5), ctx.getBean(AuthProperties.class).accessTtl()));
    }

    @Test
    void contextFailsToStartWithNoIssuer() throws Exception
    {
        String b64 = Base64.getEncoder().encodeToString(pem().getBytes());

        new ApplicationContextRunner()
                .withConfiguration(UserConfigurations.of(TokenConfig.class))
                .withPropertyValues("auth.private-key-b64=" + b64)
                .run(ctx -> assertTrue(ctx.getStartupFailure() != null));
    }

    @Test
    void contextFailsToStartWithNoKeyConfigured()
    {
        runner.run(ctx -> assertTrue(ctx.getStartupFailure() != null));
    }
}
