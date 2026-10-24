package com.blinddating.auth.config;

import com.blinddating.auth.ratelimit.IpRateLimitFilter;
import com.blinddating.auth.ratelimit.RateLimitProperties;

import org.springframework.boot.context.properties.EnableConfigurationProperties;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.http.HttpMethod;
import org.springframework.security.config.Customizer;
import org.springframework.security.config.annotation.web.builders.HttpSecurity;
import org.springframework.security.config.annotation.web.configurers.AbstractHttpConfigurer;
import org.springframework.security.config.http.SessionCreationPolicy;
import org.springframework.security.web.SecurityFilterChain;
import org.springframework.security.web.authentication.UsernamePasswordAuthenticationFilter;

@Configuration
@EnableConfigurationProperties(RateLimitProperties.class)
public class SecurityConfig
{

    @Bean
    public SecurityFilterChain securityFilterChain(HttpSecurity http, RateLimitProperties limits)
            throws Exception
    {
        http
                // no cookies or server sessions, so there is nothing for CSRF to protect
                .csrf(AbstractHttpConfigurer::disable)
                .sessionManagement(s -> s.sessionCreationPolicy(SessionCreationPolicy.STATELESS))
                // created here, not as a @Bean: a Filter bean would also be auto-registered
                // as a plain servlet filter and run twice
                .addFilterBefore(new IpRateLimitFilter(limits),
                        UsernamePasswordAuthenticationFilter.class)
                .authorizeHttpRequests(auth -> auth
                        .requestMatchers("/.well-known/jwks.json").permitAll()
                        .requestMatchers(HttpMethod.POST, "/auth/register").permitAll()
                        .requestMatchers(HttpMethod.POST, "/auth/login").permitAll()
                        // default-deny: each new endpoint must be opened here on purpose
                        .anyRequest().denyAll())
                .headers(Customizer.withDefaults());
        return http.build();
    }
}
