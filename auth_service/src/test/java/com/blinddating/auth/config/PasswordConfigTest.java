package com.blinddating.auth.config;

import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotEquals;
import static org.junit.jupiter.api.Assertions.assertTrue;

import org.junit.jupiter.api.Test;
import org.springframework.security.crypto.password.PasswordEncoder;

class PasswordConfigTest
{

    private final PasswordEncoder encoder = new PasswordConfig().passwordEncoder();

    @Test
    void correctPasswordMatches()
    {
        String hash = encoder.encode("correct horse battery staple");
        assertTrue(encoder.matches("correct horse battery staple", hash));
    }

    @Test
    void wrongPasswordIsRejected()
    {
        String hash = encoder.encode("correct horse battery staple");
        assertFalse(encoder.matches("wrong password", hash));
    }

    @Test
    void samePasswordHashesDifferentlyEachTime()
    {
        // a random salt per call, so equal passwords never produce equal hashes
        assertNotEquals(encoder.encode("hunter2"), encoder.encode("hunter2"));
    }

    @Test
    void hashIsArgon2id()
    {
        assertTrue(encoder.encode("hunter2").startsWith("$argon2id$"));
    }
}
