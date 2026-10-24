package com.blinddating.auth.account;

/** One exception for "no such user" and "wrong password": callers must not tell them apart. */
public class InvalidCredentialsException extends RuntimeException
{

    public InvalidCredentialsException()
    {
        super("invalid credentials");
    }
}
