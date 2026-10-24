package com.blinddating.auth.account;

import com.blinddating.auth.ratelimit.LoginAttemptLimiter;
import com.blinddating.auth.ratelimit.TooManyAttemptsException;
import com.blinddating.auth.store.User;
import com.blinddating.auth.store.UserRepository;
import com.blinddating.auth.token.AuthProperties;
import com.blinddating.auth.token.TokenService;

import java.util.Optional;
import java.util.UUID;

import org.springframework.security.crypto.password.PasswordEncoder;
import org.springframework.stereotype.Service;

@Service
public class LoginService
{

    private final UserRepository users;
    private final PasswordEncoder encoder;
    private final TokenService tokens;
    private final AuthProperties props;
    private final LoginAttemptLimiter attempts;

    /**
     * Checked against when the email is unknown, so that path costs one argon2
     * verification just like a real user's. Built from the live encoder so its
     * cost parameters always match.
     */
    private final String dummyHash;

    public LoginService(UserRepository users, PasswordEncoder encoder,
                        TokenService tokens, AuthProperties props,
                        LoginAttemptLimiter attempts)
    {
        this.users = users;
        this.encoder = encoder;
        this.tokens = tokens;
        this.props = props;
        this.attempts = attempts;
        this.dummyHash = encoder.encode(UUID.randomUUID().toString());
    }

    /**
     * @throws InvalidCredentialsException for an unknown email and for a wrong
     *         password alike, after the same amount of hashing work
     * @throws TooManyAttemptsException once the email has used up its failed attempts,
     *         before any hashing, even if this password would have been right
     */
    public LoginResult login(String email, String rawPassword)
    {
        attempts.ensureAllowed(email);

        Optional<User> found = users.findByEmail(email);

        String hashToCheck = found.map(User::passwordHash).orElse(dummyHash);
        boolean passwordOk = encoder.matches(rawPassword, hashToCheck);

        if (found.isEmpty() || !passwordOk)
        {
            attempts.recordFailure(email);
            throw new InvalidCredentialsException();
        }

        attempts.recordSuccess(email);
        String accessToken = tokens.issueAccessToken(found.get().id());
        return new LoginResult(accessToken, props.accessTtl().toSeconds());
    }
}
