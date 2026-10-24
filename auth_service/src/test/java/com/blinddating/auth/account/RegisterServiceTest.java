package com.blinddating.auth.account;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.blinddating.auth.config.PasswordConfig;
import com.blinddating.auth.store.EmailAlreadyRegisteredException;
import com.blinddating.auth.store.User;
import com.blinddating.auth.store.UserRepository;

import java.time.Instant;
import java.util.HashMap;
import java.util.Map;
import java.util.Optional;
import java.util.UUID;

import org.junit.jupiter.api.Test;
import org.springframework.security.crypto.password.PasswordEncoder;

class RegisterServiceTest
{

    /** Minimal in-memory stand-in, so this test needs no database. */
    static class InMemoryUsers implements UserRepository
    {
        final Map<String, User> byLowerEmail = new HashMap<>();

        @Override
        public User create(String email, String passwordHash)
        {
            if (byLowerEmail.containsKey(email.toLowerCase()))
            {
                throw new EmailAlreadyRegisteredException();
            }
            User u = new User(UUID.randomUUID(), email, passwordHash, Instant.now());
            byLowerEmail.put(email.toLowerCase(), u);
            return u;
        }

        @Override
        public Optional<User> findByEmail(String email)
        {
            return Optional.ofNullable(byLowerEmail.get(email.toLowerCase()));
        }
    }

    private final InMemoryUsers users = new InMemoryUsers();
    private final PasswordEncoder encoder = new PasswordConfig().passwordEncoder();
    private final RegisterService service = new RegisterService(users, encoder);

    @Test
    void storesAnArgon2HashNeverThePlainPassword()
    {
        User u = service.register("a@example.com", "correct horse battery");

        assertNotEquals("correct horse battery", u.passwordHash());
        assertTrue(u.passwordHash().startsWith("$argon2id$"));
        assertTrue(encoder.matches("correct horse battery", u.passwordHash()));
    }

    @Test
    void returnsTheCreatedUser()
    {
        User u = service.register("a@example.com", "correct horse battery");

        assertEquals("a@example.com", u.email());
        assertEquals(u, users.findByEmail("a@example.com").orElseThrow());
    }

    @Test
    void duplicateEmailPropagates()
    {
        service.register("Alice@example.com", "correct horse battery");

        assertThrows(EmailAlreadyRegisteredException.class,
                () -> service.register("alice@example.com", "another password"));
    }
}
