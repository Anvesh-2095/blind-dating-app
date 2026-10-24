package com.blinddating.auth.account;

import com.blinddating.auth.store.User;
import com.blinddating.auth.store.UserRepository;

import org.springframework.security.crypto.password.PasswordEncoder;
import org.springframework.stereotype.Service;

@Service
public class RegisterService
{

    private final UserRepository users;
    private final PasswordEncoder encoder;

    public RegisterService(UserRepository users, PasswordEncoder encoder)
    {
        this.users = users;
        this.encoder = encoder;
    }

    /**
     * Hashes the password and stores a new user. Input shape (email format,
     * password length) is validated at the API edge, not here.
     *
     * @throws com.blinddating.auth.store.EmailAlreadyRegisteredException on a duplicate email
     */
    public User register(String email, String rawPassword)
    {
        return users.create(email, encoder.encode(rawPassword));
    }
}
