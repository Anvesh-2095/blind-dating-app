package com.blinddating.auth.token;

import com.nimbusds.jose.JOSEException;
import com.nimbusds.jose.JOSEObjectType;
import com.nimbusds.jose.JWSAlgorithm;
import com.nimbusds.jose.JWSHeader;
import com.nimbusds.jose.crypto.RSASSASigner;
import com.nimbusds.jose.jwk.RSAKey;
import com.nimbusds.jwt.JWTClaimsSet;
import com.nimbusds.jwt.SignedJWT;

import java.time.Clock;
import java.time.Instant;
import java.util.Date;
import java.util.UUID;

import org.springframework.stereotype.Service;

@Service
public class TokenService
{

    private final RSAKey signingKey;
    private final RSASSASigner signer;
    private final AuthProperties props;
    private final Clock clock;

    public TokenService(RSAKey signingKey, AuthProperties props, Clock clock)
    {
        this.signingKey = signingKey;
        this.props = props;
        this.clock = clock;
        try
        {
            this.signer = new RSASSASigner(signingKey);
        }
        catch (JOSEException e)
        {
            throw new IllegalStateException("signing key unusable for RS256");
        }
    }

    /**
     * Returns a signed RS256 JWT whose "sub" is the user id: the only identity
     * claim consumers may trust (matchmaking invariant 2).
     */
    public String issueAccessToken(UUID userId)
    {
        Instant now = clock.instant();

        JWTClaimsSet claims = new JWTClaimsSet.Builder()
                .subject(userId.toString())
                .issuer(props.issuer())
                .issueTime(Date.from(now))
                .expirationTime(Date.from(now.plus(props.accessTtl())))
                .jwtID(UUID.randomUUID().toString())
                .build();

        JWSHeader header = new JWSHeader.Builder(JWSAlgorithm.RS256)
                .keyID(signingKey.getKeyID())
                .type(JOSEObjectType.JWT)
                .build();

        try
        {
            SignedJWT jwt = new SignedJWT(header, claims);
            jwt.sign(signer);
            return jwt.serialize();
        }
        catch (JOSEException e)
        {
            throw new IllegalStateException("failed to sign access token");
        }
    }
}
