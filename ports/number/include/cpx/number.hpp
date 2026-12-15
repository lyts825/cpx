#pragma once

#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <limits>
#include <numeric>
#include <utility>
#include <vector>

namespace cpx::number {

using i64 = std::int64_t;
using u64 = std::uint64_t;

inline result<i64> checked_add(i64 a, i64 b) {
    if ((b > 0 && a > (std::numeric_limits<i64>::max)() - b) ||
        (b < 0 && a < (std::numeric_limits<i64>::min)() - b)) return errc::too_large;
    return a + b;
}

inline result<i64> checked_sub(i64 a, i64 b) {
    if ((b < 0 && a > (std::numeric_limits<i64>::max)() + b) ||
        (b > 0 && a < (std::numeric_limits<i64>::min)() + b)) return errc::too_large;
    return a - b;
}

inline result<i64> checked_mul(i64 a, i64 b) {
    constexpr i64 lo = (std::numeric_limits<i64>::min)();
    constexpr i64 hi = (std::numeric_limits<i64>::max)();
    if (a > 0 && (b > hi / a || b < lo / a)) return errc::too_large;
    if (a < 0 && ((b > 0 && a < lo / b) || (b < 0 && a < hi / b))) return errc::too_large;
    return a * b;
}

inline result<u64> lcm(u64 a, u64 b) {
    if (!a || !b) return u64{0};
    a /= std::gcd(a, b);
    if (a > (std::numeric_limits<u64>::max)() / b) return errc::too_large;
    return a * b;
}

namespace detail {

// Both operands are reduced. Never form an overflowing sum or product.
inline u64 add(u64 a, u64 b, u64 m) {
    return a >= m - b ? a - (m - b) : a + b;
}

inline u64 mul(u64 a, u64 b, u64 m) {
    if (!a || b <= (std::numeric_limits<u64>::max)() / a) return a * b % m;
    u64 out = 0;
    while (b) {
        if (b & 1) out = add(out, a, m);
        b >>= 1;
        a = add(a, a, m);
    }
    return out;
}

inline u64 power(u64 a, u64 exponent, u64 m) {
    u64 out = 1 % m;
    a %= m;
    while (exponent) {
        if (exponent & 1) out = mul(out, a, m);
        exponent >>= 1;
        if (exponent) a = mul(a, a, m);
    }
    return out;
}

} // namespace detail

inline result<u64> mul_mod(u64 a, u64 b, u64 modulus) {
    if (!modulus) return errc::invalid_argument;
    return detail::mul(a % modulus, b % modulus, modulus);
}

inline result<u64> pow_mod(u64 a, u64 exponent, u64 modulus) {
    if (!modulus) return errc::invalid_argument;
    return detail::power(a, exponent, modulus);
}

inline result<u64> inverse_mod(u64 a, u64 modulus) {
    if (modulus < 2) return errc::invalid_argument;
    // Extended Euclid with coefficients reduced modulo m, even for m > INT64_MAX.
    u64 r = modulus, s = a % modulus, x = 0, y = 1;
    while (s) {
        const u64 t = detail::mul((r / s) % modulus, y, modulus);
        const u64 next = x >= t ? x - t : modulus - (t - x);
        r %= s;
        std::swap(r, s);
        x = y;
        y = next;
    }
    if (r != 1) return errc::not_found;
    return x;
}

struct congruence {
    u64 remainder;
    u64 modulus;
};

// Generalized Chinese remainder theorem. Non-coprime moduli are allowed.
inline result<congruence> combine(congruence a, congruence b) {
    if (!a.modulus || !b.modulus) return errc::invalid_argument;
    a.remainder %= a.modulus;
    b.remainder %= b.modulus;
    const u64 g = std::gcd(a.modulus, b.modulus);
    if (a.remainder % g != b.remainder % g) return errc::not_found;
    auto period = lcm(a.modulus, b.modulus);
    if (!period) return period.error();
    const u64 n = b.modulus / g;
    if (n == 1) return a;
    const u64 x = a.remainder % b.modulus;
    const u64 diff = b.remainder >= x ? b.remainder - x : b.modulus - (x - b.remainder);
    auto inv = inverse_mod(a.modulus / g, n);
    if (!inv) return inv.error();
    const u64 step = detail::mul(diff / g, *inv, n);
    return congruence{a.remainder + a.modulus * step, *period};
}

// The first twelve prime bases suffice below 2^64 (Sorenson & Webster,
// Strong Pseudoprimes to Twelve Prime Bases, Theorem 1.1).
inline bool is_prime(u64 n) {
    if (n < 2) return false;
    constexpr u64 bases[] = {2, 3, 5, 7, 11, 13, 17, 19, 23, 29, 31, 37};
    for (auto p : bases)
        if (n % p == 0) return n == p;
    u64 d = n - 1;
    unsigned shifts = 0;
    while (!(d & 1)) { ++shifts; d >>= 1; }
    for (auto a : bases) {
        u64 x = detail::power(a, d, n);
        if (x == 1 || x == n - 1) continue;
        for (unsigned r = 1; r < shifts && x != n - 1; ++r) x = detail::mul(x, x, n);
        if (x != n - 1) return false;
    }
    return true;
}

// Inclusive upper bound. The default budget also works on small Wasm heaps.
inline result<std::vector<std::uint32_t>> primes_up_to(u64 limit,
                                                       std::uint32_t budget = 10000000) {
    if (limit > budget) return errc::too_large;
    std::vector<std::uint32_t> primes;
    if (limit < 2) return primes;
    primes.push_back(2);
    std::vector<bool> composite(static_cast<std::size_t>(limit / 2 + 1));
    for (u64 i = 3; i <= limit; i += 2) {
        if (composite[static_cast<std::size_t>(i / 2)]) continue;
        primes.push_back(static_cast<std::uint32_t>(i));
        if (i > limit / i) continue;
        for (u64 j = i * i; j <= limit; j += 2 * i)
            composite[static_cast<std::size_t>(j / 2)] = true;
    }
    return primes;
}

struct factor {
    u64 prime;
    unsigned exponent;
};

inline result<std::vector<factor>> factorize(u64 n, u64 trial_limit = 1000000) {
    if (!n) return errc::invalid_argument;
    std::vector<factor> out;
    if (is_prime(n)) return std::vector<factor>{{n, 1}};
    for (u64 p = 2; p <= n / p; p += p == 2 ? 1 : 2) {
        if (p > trial_limit) return errc::too_large;
        if (n % p) continue;
        unsigned count = 0;
        do { ++count; n /= p; } while (n % p == 0);
        out.push_back({p, count});
        if (is_prime(n)) break;
    }
    if (n > 1) out.push_back({n, 1});
    return out;
}

inline result<u64> binomial(u64 n, u64 k) {
    if (k > n) return errc::invalid_argument;
    k = (std::min)(k, n - k);
    u64 value = 1;
    for (u64 i = 1; i <= k; ++i) {
        u64 numerator = n - k + i;
        const u64 g = std::gcd(numerator, i);
        numerator /= g;
        // The remaining denominator divides the previous binomial exactly.
        value /= i / g;
        if (value > (std::numeric_limits<u64>::max)() / numerator) return errc::too_large;
        value *= numerator;
    }
    return value;
}

} // namespace cpx::number
