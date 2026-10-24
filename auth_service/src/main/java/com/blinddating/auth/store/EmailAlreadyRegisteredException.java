package com.blinddating.auth.store;

public class EmailAlreadyRegisteredException extends RuntimeException
{

    public EmailAlreadyRegisteredException()
    {
        // deliberately no email in the message: it would end up in logs
        super("email already registered");
    }
}
