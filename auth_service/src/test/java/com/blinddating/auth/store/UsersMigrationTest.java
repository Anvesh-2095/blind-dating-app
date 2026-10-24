package com.blinddating.auth.store;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;

import java.util.UUID;

import org.flywaydb.core.Flyway;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.dao.DuplicateKeyException;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.jdbc.datasource.DriverManagerDataSource;
import org.testcontainers.containers.PostgreSQLContainer;
import org.testcontainers.junit.jupiter.Container;
import org.testcontainers.junit.jupiter.Testcontainers;

// Skipped (not failed) when Docker is not running, so the rest of the suite stays runnable.
@Testcontainers(disabledWithoutDocker = true)
class UsersMigrationTest
{

    @Container
    static PostgreSQLContainer<?> pg = new PostgreSQLContainer<>("postgres:16-alpine");

    private JdbcTemplate jdbc;

    @BeforeEach
    void migrateCleanSchema()
    {
        DriverManagerDataSource ds = new DriverManagerDataSource(
                pg.getJdbcUrl(), pg.getUsername(), pg.getPassword());
        Flyway.configure().dataSource(ds).cleanDisabled(false).load().clean();
        Flyway.configure().dataSource(ds).load().migrate();
        jdbc = new JdbcTemplate(ds);
    }

    private void insert(String email)
    {
        jdbc.update("INSERT INTO users (id, email, password_hash) VALUES (?, ?, 'h')",
                UUID.randomUUID(), email);
    }

    @Test
    void insertedUserGetsACreatedAtTimestamp()
    {
        insert("a@example.com");

        Integer rows = jdbc.queryForObject(
                "SELECT count(*) FROM users WHERE created_at IS NOT NULL", Integer.class);
        assertEquals(1, rows);
    }

    @Test
    void emailIsUniqueIgnoringCase()
    {
        insert("Alice@Example.com");

        assertThrows(DuplicateKeyException.class, () -> insert("alice@example.com"));
    }

    @Test
    void differentEmailsCoexist()
    {
        insert("a@example.com");
        insert("b@example.com");

        assertEquals(2, jdbc.queryForObject("SELECT count(*) FROM users", Integer.class));
    }
}
