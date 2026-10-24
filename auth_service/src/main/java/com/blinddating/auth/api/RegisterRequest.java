package com.blinddating.auth.api;

import jakarta.validation.constraints.Email;
import jakarta.validation.constraints.NotBlank;
import jakarta.validation.constraints.Size;

public record RegisterRequest(
        @NotBlank @Email @Size(max = 254) String email,
        // max stops a megabyte-long password from turning argon2 into a DoS lever
        @NotBlank @Size(min = 10, max = 128) String password)
{

    /** A record's default toString prints every field; this one must not print the password. */
    @Override
    public String toString()
    {
        return "RegisterRequest[email=" + email + ", password=<redacted>]";
    }
}
