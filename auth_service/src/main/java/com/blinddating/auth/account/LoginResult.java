package com.blinddating.auth.account;

public record LoginResult(String accessToken, long expiresInSeconds)
{
}
