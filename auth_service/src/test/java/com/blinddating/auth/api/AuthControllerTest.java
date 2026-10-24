package com.blinddating.auth.api;

import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.mockito.ArgumentMatchers.anyString;
import static org.mockito.Mockito.never;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.content;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.header;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import com.blinddating.auth.account.InvalidCredentialsException;
import com.blinddating.auth.account.LoginResult;
import com.blinddating.auth.account.LoginService;
import com.blinddating.auth.account.RegisterService;
import com.blinddating.auth.config.SecurityConfig;
import com.blinddating.auth.ratelimit.TooManyAttemptsException;
import com.blinddating.auth.store.EmailAlreadyRegisteredException;
import com.blinddating.auth.store.User;

import java.time.Instant;
import java.util.UUID;

import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.autoconfigure.web.servlet.WebMvcTest;
import org.springframework.boot.test.mock.mockito.MockBean;
import org.springframework.context.annotation.Import;
import org.springframework.http.MediaType;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.test.web.servlet.request.MockHttpServletRequestBuilder;

// high per-IP limits: this class sends many requests from one address and is not testing limits
@WebMvcTest(value = AuthController.class, properties = {
        "auth.rate-limit.login-per-ip-per-minute=1000",
        "auth.rate-limit.register-per-ip-per-minute=1000"})
@Import({SecurityConfig.class, ApiExceptionHandler.class})
class AuthControllerTest
{

    private static final String PASSWORD = "correct horse battery";

    @Autowired
    MockMvc mvc;

    @MockBean
    RegisterService registerService;

    @MockBean
    LoginService loginService;

    private MockHttpServletRequestBuilder register(String json)
    {
        return post("/auth/register").contentType(MediaType.APPLICATION_JSON).content(json);
    }

    private static String body(String email, String password)
    {
        return "{\"email\":\"" + email + "\",\"password\":\"" + password + "\"}";
    }

    @Test
    void createsAccountAndReturnsIdAndEmailOnly() throws Exception
    {
        UUID id = UUID.randomUUID();
        when(registerService.register("a@example.com", PASSWORD))
                .thenReturn(new User(id, "a@example.com", "$argon2id$secret-hash", Instant.now()));

        String response = mvc.perform(register(body("a@example.com", PASSWORD)))
                .andExpect(status().isCreated())
                .andExpect(jsonPath("$.id").value(id.toString()))
                .andExpect(jsonPath("$.email").value("a@example.com"))
                .andReturn().getResponse().getContentAsString();

        assertFalse(response.contains("argon2"));
        assertFalse(response.contains(PASSWORD));
    }

    @Test
    void duplicateEmailIs409() throws Exception
    {
        when(registerService.register(anyString(), anyString()))
                .thenThrow(new EmailAlreadyRegisteredException());

        mvc.perform(register(body("a@example.com", PASSWORD)))
                .andExpect(status().isConflict())
                .andExpect(jsonPath("$.error").value("email already registered"));
    }

    @Test
    void badEmailIs400WithFieldNameOnly() throws Exception
    {
        mvc.perform(register(body("not-an-email", PASSWORD)))
                .andExpect(status().isBadRequest())
                .andExpect(jsonPath("$.fields.email").exists())
                .andExpect(jsonPath("$.fields.password").doesNotExist());
        verify(registerService, never()).register(anyString(), anyString());
    }

    @Test
    void shortPasswordIs400AndTheValueIsNotEchoed() throws Exception
    {
        String response = mvc.perform(register(body("a@example.com", "short")))
                .andExpect(status().isBadRequest())
                .andExpect(jsonPath("$.fields.password").exists())
                .andReturn().getResponse().getContentAsString();

        assertFalse(response.contains("short\""));
    }

    @Test
    void overlongPasswordIs400() throws Exception
    {
        mvc.perform(register(body("a@example.com", "x".repeat(129))))
                .andExpect(status().isBadRequest())
                .andExpect(jsonPath("$.fields.password").exists());
        verify(registerService, never()).register(anyString(), anyString());
    }

    @Test
    void missingFieldsAre400() throws Exception
    {
        mvc.perform(register("{}"))
                .andExpect(status().isBadRequest())
                .andExpect(jsonPath("$.fields.email").exists())
                .andExpect(jsonPath("$.fields.password").exists());
    }

    @Test
    void malformedJsonIs400() throws Exception
    {
        mvc.perform(register("{not json"))
                .andExpect(status().isBadRequest())
                .andExpect(content().string(org.hamcrest.Matchers.containsString("malformed")));
    }

    @Test
    void onlyPostIsOpenOnRegister() throws Exception
    {
        mvc.perform(get("/auth/register")).andExpect(status().isForbidden());
    }

    @Test
    void toStringRedactsThePassword()
    {
        assertFalse(new RegisterRequest("a@example.com", PASSWORD).toString().contains(PASSWORD));
        assertFalse(new LoginRequest("a@example.com", PASSWORD).toString().contains(PASSWORD));
    }

    private MockHttpServletRequestBuilder login(String json)
    {
        return post("/auth/login").contentType(MediaType.APPLICATION_JSON).content(json);
    }

    @Test
    void loginReturnsBearerTokenAndExpiry() throws Exception
    {
        when(loginService.login("a@example.com", PASSWORD))
                .thenReturn(new LoginResult("the.jwt.value", 900));

        mvc.perform(login(body("a@example.com", PASSWORD)))
                .andExpect(status().isOk())
                .andExpect(jsonPath("$.accessToken").value("the.jwt.value"))
                .andExpect(jsonPath("$.tokenType").value("Bearer"))
                .andExpect(jsonPath("$.expiresIn").value(900));
    }

    @Test
    void badCredentialsIs401WithAGenericBody() throws Exception
    {
        when(loginService.login(anyString(), anyString()))
                .thenThrow(new InvalidCredentialsException());

        mvc.perform(login(body("a@example.com", PASSWORD)))
                .andExpect(status().isUnauthorized())
                .andExpect(content().json("{\"error\":\"invalid credentials\"}", true));
    }

    @Test
    void lockedEmailIs429WithRetryAfterAndAGenericBody() throws Exception
    {
        when(loginService.login(anyString(), anyString()))
                .thenThrow(new TooManyAttemptsException(120));

        mvc.perform(login(body("a@example.com", PASSWORD)))
                .andExpect(status().isTooManyRequests())
                .andExpect(header().string("Retry-After", "120"))
                .andExpect(content().json("{\"error\":\"too many attempts\"}", true));
    }

    @Test
    void loginWithMissingFieldsIs400AndNeverReachesTheService() throws Exception
    {
        mvc.perform(login("{}")).andExpect(status().isBadRequest());
        verify(loginService, never()).login(anyString(), anyString());
    }

    @Test
    void loginAcceptsShortPasswordsSoThePolicyIsNotRevealed() throws Exception
    {
        when(loginService.login("a@example.com", "short"))
                .thenThrow(new InvalidCredentialsException());

        mvc.perform(login(body("a@example.com", "short")))
                .andExpect(status().isUnauthorized());
    }

    @Test
    void onlyPostIsOpenOnLogin() throws Exception
    {
        mvc.perform(get("/auth/login")).andExpect(status().isForbidden());
    }
}
