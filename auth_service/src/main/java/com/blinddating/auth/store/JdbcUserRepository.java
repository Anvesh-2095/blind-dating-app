package com.blinddating.auth.store;

import java.sql.ResultSet;
import java.sql.SQLException;
import java.time.OffsetDateTime;
import java.util.Optional;
import java.util.UUID;

import org.springframework.dao.DuplicateKeyException;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Repository;

@Repository
public class JdbcUserRepository implements UserRepository
{

    private final JdbcClient jdbc;

    public JdbcUserRepository(JdbcClient jdbc)
    {
        this.jdbc = jdbc;
    }

    @Override
    public User create(String email, String passwordHash)
    {
        UUID id = UUID.randomUUID();
        try
        {
            // RETURNING hands back the database-assigned created_at in the same round trip
            OffsetDateTime createdAt = jdbc.sql("""
                            INSERT INTO users (id, email, password_hash)
                            VALUES (:id, :email, :hash)
                            RETURNING created_at
                            """)
                    .param("id", id)
                    .param("email", email)
                    .param("hash", passwordHash)
                    .query(OffsetDateTime.class)
                    .single();
            return new User(id, email, passwordHash, createdAt.toInstant());
        }
        catch (DuplicateKeyException e)
        {
            throw new EmailAlreadyRegisteredException();
        }
    }

    @Override
    public Optional<User> findByEmail(String email)
    {
        return jdbc.sql("""
                        SELECT id, email, password_hash, created_at
                        FROM users
                        WHERE lower(email) = lower(:email)
                        """)
                .param("email", email)
                .query(JdbcUserRepository::mapRow)
                .optional();
    }

    private static User mapRow(ResultSet rs, int rowNum) throws SQLException
    {
        return new User(
                rs.getObject("id", UUID.class),
                rs.getString("email"),
                rs.getString("password_hash"),
                rs.getObject("created_at", OffsetDateTime.class).toInstant());
    }
}
