#include <cpx/decimal.hpp>
#include <cpx/fault.hpp>
#include <cpx/fault_diag.hpp>
#include <cpx/fault_result.hpp>
#include <cstdio>

enum class checkout_errc { missing_discount = 1, invalid_amount, excessive_discount };

template<> struct cpx::fault::domain<checkout_errc> {
    static constexpr std::uint32_t id = 0x43484b01;
    static constexpr std::string_view name = "checkout";
};

using money = cpx::decimal::fixed<2>;
using amount = cpx::outcome<money, checkout_errc>;

amount parse_amount(const char* field, const char* input) {
    if (!input) return cpx::fail(checkout_errc::missing_discount);
    auto value = cpx::fault::from_result(money::parse(input));
    if (!value) {
        return KAEDE_FAIL(checkout_errc::invalid_amount)
            .context("Expected an exact amount in cents").field("argument", field)
            .cause(value.error());
    }
    if (value->units() < 0) {
        return KAEDE_FAIL(checkout_errc::invalid_amount)
            .context("Amount must be nonnegative").field("argument", field);
    }
    return *value;
}

cpx::outcome<money, checkout_errc, cpx::errc> total(const char* price, const char* discount) {
    KAEDE_TRY(base, parse_amount("price", price));
    KAEDE_TRY(off, parse_amount("discount", discount)
        .recover<checkout_errc::missing_discount>([] { return money{}; }));
    if (off.units() > base.units())
        return KAEDE_FAIL(checkout_errc::excessive_discount).context("Discount exceeds price");
    KAEDE_TRY(due, cpx::fault::from_result(base.subtract(off)));
    return due;
}

int main(int argc, char** argv) {
    if (argc != 2 && argc != 3)
        return cpx::diag::error("USAGE").message("checkout PRICE [DISCOUNT]").json().exit(2);
    auto due = total(argv[1], argc == 3 ? argv[2] : nullptr);
    if (!due) return cpx::fault::diagnostic(due.error(), "CHECKOUT").json().exit(2);
    std::printf("total=%s\n", due->str().c_str());
}
