package com.blinddating.auth.store;

import java.util.Optional;

public interface UserRepository
{

    /**
     * Inserts a new user with a freshly generated id.
     *
     * @throws EmailAlreadyRegisteredException if the email exists, ignoring case
     */
    User create(String email, String passwordHash);

    /** Case-insensitive lookup; the returned user keeps the email as originally stored. */
    Optional<User> findByEmail(String email);
}
