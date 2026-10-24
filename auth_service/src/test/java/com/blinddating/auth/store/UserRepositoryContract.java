package com.blinddating.auth.store;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.util.Optional;

import org.junit.jupiter.api.Test;

/**
 * Behaviour every UserRepository implementation (JDBC, and later JPA) must show.
 * Subclasses supply a repository wired to an empty users table.
 */
abstract class UserRepositoryContract
{

    abstract UserRepository repository();

    @Test
    void createReturnsTheUserWithGeneratedIdAndTimestamp()
    {
        User u = repository().create("a@example.com", "hash-a");

        assertNotNull(u.id());
        assertNotNull(u.createdAt());
        assertEquals("a@example.com", u.email());
        assertEquals("hash-a", u.passwordHash());
    }

    @Test
    void eachUserGetsADistinctId()
    {
        User a = repository().create("a@example.com", "h");
        User b = repository().create("b@example.com", "h");

        assertNotEquals(a.id(), b.id());
    }

    @Test
    void findByEmailReturnsWhatWasCreated()
    {
        User created = repository().create("a@example.com", "hash-a");

        Optional<User> found = repository().findByEmail("a@example.com");

        assertTrue(found.isPresent());
        assertEquals(created.id(), found.get().id());
        assertEquals("hash-a", found.get().passwordHash());
        assertEquals(created.createdAt(), found.get().createdAt());
    }

    @Test
    void findByEmailIgnoresCaseButKeepsStoredSpelling()
    {
        repository().create("Alice@Example.com", "h");

        Optional<User> found = repository().findByEmail("alice@EXAMPLE.com");

        assertTrue(found.isPresent());
        assertEquals("Alice@Example.com", found.get().email());
    }

    @Test
    void findByEmailIsEmptyForUnknownEmail()
    {
        repository().create("a@example.com", "h");

        assertTrue(repository().findByEmail("nobody@example.com").isEmpty());
    }

    @Test
    void duplicateEmailIsRejectedIgnoringCase()
    {
        repository().create("Alice@Example.com", "h");

        assertThrows(EmailAlreadyRegisteredException.class,
                () -> repository().create("alice@example.com", "other"));
    }

    @Test
    void duplicateExceptionDoesNotLeakTheEmail()
    {
        repository().create("secret@example.com", "h");

        EmailAlreadyRegisteredException e = assertThrows(EmailAlreadyRegisteredException.class,
                () -> repository().create("secret@example.com", "h"));
        assertTrue(!e.getMessage().contains("secret"));
    }
}
