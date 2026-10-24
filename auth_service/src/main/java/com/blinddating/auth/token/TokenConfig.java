package com.blinddating.auth.token;

import com.nimbusds.jose.jwk.RSAKey;

import java.time.Clock;

import org.springframework.boot.context.properties.EnableConfigurationProperties;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;

@Configuration
@EnableConfigurationProperties(AuthProperties.class)
public class TokenConfig
{

    @Bean
    public Clock clock()
    {
        return Clock.systemUTC();
    }

    @Bean
    public RSAKey signingKey(AuthProperties props)
    {
        String pem = RsaKeyProvider.loadPem(props.privateKeyB64(), props.privateKeyPath());
        return RsaKeyProvider.parsePem(pem);
    }
}
