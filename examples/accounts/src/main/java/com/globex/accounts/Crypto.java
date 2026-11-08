package com.globex.accounts;

import javax.crypto.Mac;
import javax.crypto.SecretKeyFactory;
import javax.crypto.spec.PBEKeySpec;
import javax.crypto.spec.SecretKeySpec;
import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.security.MessageDigest;
import java.security.SecureRandom;
import java.util.Base64;
import java.util.HexFormat;

/** Password hashing (PBKDF2-HMAC-SHA512 from the JDK), random tokens and HMACs. */
final class Crypto {
    private Crypto() {}

    private static final SecureRandom RANDOM = new SecureRandom();
    private static final String ALGO = "PBKDF2WithHmacSHA512";
    /** OWASP's 2023+ recommendation for PBKDF2-HMAC-SHA512. */
    static final int ITERATIONS = 210_000;
    private static final Base64.Encoder B64 = Base64.getEncoder().withoutPadding();
    private static final Base64.Decoder B64D = Base64.getDecoder();
    /** Verified against when the email is unknown, so timing doesn't reveal which emails exist. */
    private static final String DUMMY = hashPassword("not-a-real-password");

    /** Returns "pbkdf2-sha512$iterations$salt$hash" (base64 salt and hash). */
    static String hashPassword(String password) {
        byte[] salt = new byte[16];
        RANDOM.nextBytes(salt);
        byte[] dk = pbkdf2(password, salt, ITERATIONS);
        return "pbkdf2-sha512$" + ITERATIONS + "$" + B64.encodeToString(salt) + "$" + B64.encodeToString(dk);
    }

    /** Constant-time check of password against a stored hash; malformed or "!" hashes never match. */
    static boolean verifyPassword(String password, String stored) {
        String[] p = stored == null ? new String[0] : stored.split("\\$");
        if (p.length != 4 || !p[0].equals("pbkdf2-sha512")) {
            verifyPassword(password, DUMMY);
            return false;
        }
        byte[] salt = B64D.decode(p[2]);
        byte[] want = B64D.decode(p[3]);
        byte[] got = pbkdf2(password, salt, Integer.parseInt(p[1]));
        return MessageDigest.isEqual(want, got);
    }

    /** Spends the same time as a real verification (for unknown emails). */
    static void burn(String password) {
        verifyPassword(password, DUMMY);
    }

    private static byte[] pbkdf2(String password, byte[] salt, int iterations) {
        try {
            PBEKeySpec spec = new PBEKeySpec(password.toCharArray(), salt, iterations, 256);
            return SecretKeyFactory.getInstance(ALGO).generateSecret(spec).getEncoded();
        } catch (GeneralSecurityException e) {
            throw new IllegalStateException(e);
        }
    }

    /** 32 random bytes, base64url: used for session cookies and API tokens. */
    static String token() {
        byte[] b = new byte[32];
        RANDOM.nextBytes(b);
        return Base64.getUrlEncoder().withoutPadding().encodeToString(b);
    }

    /** Tokens are stored hashed, so a database leak doesn't leak live sessions. */
    static String sha256(String s) {
        try {
            return HexFormat.of().formatHex(MessageDigest.getInstance("SHA-256").digest(s.getBytes(StandardCharsets.UTF_8)));
        } catch (GeneralSecurityException e) {
            throw new IllegalStateException(e);
        }
    }

    static String hmac(byte[] key, String msg) {
        try {
            Mac mac = Mac.getInstance("HmacSHA256");
            mac.init(new SecretKeySpec(key, "HmacSHA256"));
            return Base64.getUrlEncoder().withoutPadding().encodeToString(mac.doFinal(msg.getBytes(StandardCharsets.UTF_8)));
        } catch (GeneralSecurityException e) {
            throw new IllegalStateException(e);
        }
    }

    static byte[] randomBytes(int n) {
        byte[] b = new byte[n];
        RANDOM.nextBytes(b);
        return b;
    }

    static boolean constantEquals(String a, String b) {
        if (a == null || b == null) return false;
        return MessageDigest.isEqual(a.getBytes(StandardCharsets.UTF_8), b.getBytes(StandardCharsets.UTF_8));
    }
}
