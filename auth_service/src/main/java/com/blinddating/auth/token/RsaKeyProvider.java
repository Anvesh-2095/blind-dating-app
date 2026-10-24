package com.blinddating.auth.token;

import com.nimbusds.jose.JOSEException;
import com.nimbusds.jose.jwk.RSAKey;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.security.KeyFactory;
import java.security.interfaces.RSAPrivateCrtKey;
import java.security.interfaces.RSAPublicKey;
import java.security.spec.PKCS8EncodedKeySpec;
import java.security.spec.RSAPublicKeySpec;
import java.util.Base64;

public class RsaKeyProvider
{

    static final int MIN_KEY_BITS = 2048;

    /**
     * Returns the PEM text of the signing key: the base64 env value if set,
     * otherwise the file at {@code path}. Fails if neither is configured.
     */
    static String loadPem(String envBase64, String path)
    {
        if (envBase64 != null && !envBase64.isBlank())
        {
            try
            {
                return new String(Base64.getDecoder().decode(envBase64.strip()),
                        StandardCharsets.UTF_8);
            }
            catch (IllegalArgumentException e)
            {
                throw new IllegalStateException("AUTH_PRIVATE_KEY_B64 is not valid base64");
            }
        }

        if (path != null && !path.isBlank())
        {
            try
            {
                return Files.readString(Path.of(path));
            }
            catch (IOException e)
            {
                throw new IllegalStateException("cannot read AUTH_PRIVATE_KEY_PATH: " + path);
            }
        }

        throw new IllegalStateException(
                "no signing key: set AUTH_PRIVATE_KEY_B64 or AUTH_PRIVATE_KEY_PATH");
    }

    /**
     * Parses a PKCS#8 PEM private key into a Nimbus RSAKey holding both halves,
     * with the RFC 7638 thumbprint as its key id.
     */
    static RSAKey parsePem(String pem)
    {
        try
        {
            String body = pem
                    .replace("-----BEGIN PRIVATE KEY-----", "")
                    .replace("-----END PRIVATE KEY-----", "")
                    .replaceAll("\\s", "");
            byte[] der = Base64.getDecoder().decode(body);

            KeyFactory factory = KeyFactory.getInstance("RSA");
            RSAPrivateCrtKey privateKey =
                    (RSAPrivateCrtKey) factory.generatePrivate(new PKCS8EncodedKeySpec(der));

            if (privateKey.getModulus().bitLength() < MIN_KEY_BITS)
            {
                throw new IllegalArgumentException(
                        "RSA key must be at least " + MIN_KEY_BITS + " bits");
            }

            RSAPublicKey publicKey = (RSAPublicKey) factory.generatePublic(
                    new RSAPublicKeySpec(privateKey.getModulus(), privateKey.getPublicExponent()));

            return new RSAKey.Builder(publicKey)
                    .privateKey(privateKey)
                    .keyIDFromThumbprint()
                    .build();
        }
        catch (IllegalArgumentException e)
        {
            throw e;
        }
        catch (Exception e)
        {
            // never include the PEM or the cause message: either could echo key material
            throw new IllegalArgumentException("invalid RSA private key (expected PKCS#8 PEM)");
        }
    }
}
