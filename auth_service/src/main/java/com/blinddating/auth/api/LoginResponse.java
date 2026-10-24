package com.blinddating.auth.api;

public record LoginResponse(String accessToken, String tokenType, long expiresIn)
{
}
