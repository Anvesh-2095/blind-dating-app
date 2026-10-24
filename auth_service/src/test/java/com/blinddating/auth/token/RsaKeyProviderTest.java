package com.blinddating.auth.token;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.nimbusds.jose.jwk.RSAKey;

import java.nio.file.Files;
import java.nio.file.Path;
import java.security.KeyPair;
import java.security.KeyPairGenerator;
import java.util.Base64;

import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;

class RsaKeyProviderTest
{

    private static String pemOf(int bits) throws Exception
    {
        KeyPairGenerator gen = KeyPairGenerator.getInstance("RSA");
        gen.initialize(bits);
        KeyPair pair = gen.generateKeyPair();
        String b64 = Base64.getMimeEncoder(64, "\n".getBytes())
                .encodeToString(pair.getPrivate().getEncoded());
        return "-----BEGIN PRIVATE KEY-----\n" + b64 + "\n-----END PRIVATE KEY-----\n";
    }

    @Test
    void parsesPrivateKeyAndDerivesPublicHalf() throws Exception
    {
        RSAKey key = RsaKeyProvider.parsePem(pemOf(2048));

        assertTrue(key.isPrivate());
        assertNotNull(key.toRSAPublicKey());
        assertNotNull(key.getKeyID());
    }

    @Test
    void sameKeyGivesSameKid() throws Exception
    {
        String pem = pemOf(2048);
        assertEquals(RsaKeyProvider.parsePem(pem).getKeyID(),
                RsaKeyProvider.parsePem(pem).getKeyID());
    }

    @Test
    void differentKeysGiveDifferentKids() throws Exception
    {
        assertNotEquals(RsaKeyProvider.parsePem(pemOf(2048)).getKeyID(),
                RsaKeyProvider.parsePem(pemOf(2048)).getKeyID());
    }

    @Test
    void publicJwkExposesNoPrivateMaterial() throws Exception
    {
        String json = RsaKeyProvider.parsePem(pemOf(2048)).toPublicJWK().toJSONString();

        assertTrue(json.contains("\"n\""));
        assertTrue(!json.contains("\"d\""));
    }

    @Test
    void rejectsKeysUnder2048Bits() throws Exception
    {
        assertThrows(IllegalArgumentException.class,
                () -> RsaKeyProvider.parsePem(pemOf(1024)));
    }

    @Test
    void envValueIsDecodedFromBase64()
    {
        String b64 = Base64.getEncoder().encodeToString("PEM-TEXT".getBytes());
        assertEquals("PEM-TEXT", RsaKeyProvider.loadPem(b64, null));
    }

    @Test
    void envWinsOverFile(@TempDir Path dir) throws Exception
    {
        Path file = dir.resolve("key.pem");
        Files.writeString(file, "FROM-FILE");
        String b64 = Base64.getEncoder().encodeToString("FROM-ENV".getBytes());

        assertEquals("FROM-ENV", RsaKeyProvider.loadPem(b64, file.toString()));
    }

    @Test
    void fallsBackToFileWhenEnvBlank(@TempDir Path dir) throws Exception
    {
        Path file = dir.resolve("key.pem");
        Files.writeString(file, "FROM-FILE");

        assertEquals("FROM-FILE", RsaKeyProvider.loadPem("  ", file.toString()));
        assertEquals("FROM-FILE", RsaKeyProvider.loadPem(null, file.toString()));
    }

    @Test
    void failsWhenNeitherIsSet()
    {
        assertThrows(IllegalStateException.class, () -> RsaKeyProvider.loadPem(null, null));
        assertThrows(IllegalStateException.class, () -> RsaKeyProvider.loadPem("", " "));
    }

    @Test
    void failsOnBadBase64AndDoesNotEchoIt()
    {
        IllegalStateException e = assertThrows(IllegalStateException.class,
                () -> RsaKeyProvider.loadPem("%%%secret%%%", null));
        assertTrue(!e.getMessage().contains("secret"));
    }

    @Test
    void failsOnMissingFile()
    {
        assertThrows(IllegalStateException.class,
                () -> RsaKeyProvider.loadPem(null, "does/not/exist.pem"));
    }

    @Test
    void loadedPemRoundTripsThroughParse() throws Exception
    {
        String pem = pemOf(2048);
        String b64 = Base64.getEncoder().encodeToString(pem.getBytes());

        assertEquals(RsaKeyProvider.parsePem(pem).getKeyID(),
                RsaKeyProvider.parsePem(RsaKeyProvider.loadPem(b64, null)).getKeyID());
    }

    @Test
    void rejectsGarbage()
    {
        assertThrows(IllegalArgumentException.class,
                () -> RsaKeyProvider.parsePem("not a key"));
    }
}
