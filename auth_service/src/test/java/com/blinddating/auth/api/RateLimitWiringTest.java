package com.blinddating.auth.api;

import static org.mockito.ArgumentMatchers.anyString;
import static org.mockito.Mockito.never;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.header;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import com.blinddating.auth.account.InvalidCredentialsException;
import com.blinddating.auth.account.LoginService;
import com.blinddating.auth.account.RegisterService;
import com.blinddating.auth.config.SecurityConfig;

import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.autoconfigure.web.servlet.WebMvcTest;
import org.springframework.boot.test.mock.mockito.MockBean;
import org.springframework.context.annotation.Import;
import org.springframework.http.MediaType;
import org.springframework.test.web.servlet.MockMvc;

/** Proves the IP filter really sits in the security chain in front of the controller. */
@WebMvcTest(value = AuthController.class, properties = {
        "auth.rate-limit.login-per-ip-per-minute=2",
        "auth.rate-limit.register-per-ip-per-minute=1000"})
@Import({SecurityConfig.class, ApiExceptionHandler.class})
class RateLimitWiringTest
{

    @Autowired
    MockMvc mvc;

    @MockBean
    RegisterService registerService;

    @MockBean
    LoginService loginService;

    private static final String BODY = "{\"email\":\"a@example.com\",\"password\":\"whatever\"}";

    @Test
    void thirdLoginFromTheSameIpIs429AndNeverReachesTheController() throws Exception
    {
        when(loginService.login(anyString(), anyString()))
                .thenThrow(new InvalidCredentialsException());

        mvc.perform(post("/auth/login").contentType(MediaType.APPLICATION_JSON).content(BODY))
                .andExpect(status().isUnauthorized());
        mvc.perform(post("/auth/login").contentType(MediaType.APPLICATION_JSON).content(BODY))
                .andExpect(status().isUnauthorized());
        mvc.perform(post("/auth/login").contentType(MediaType.APPLICATION_JSON).content(BODY))
                .andExpect(status().isTooManyRequests())
                .andExpect(header().exists("Retry-After"));

        // the rejected third request was stopped before the service was called
        verify(loginService, org.mockito.Mockito.times(2)).login(anyString(), anyString());
        verify(registerService, never()).register(anyString(), anyString());
    }
}
