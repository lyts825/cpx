#pragma once

#include <cpx/diag.hpp>
#include <cpx/fault_format.hpp>

namespace cpx::fault {

template<class... E>
cpx::diag::diagnostic diagnostic(const failure<E...>& error, std::string_view code = "CPX_FAULT") {
    auto output = cpx::diag::error(code);
    output.message(describe(error));
    return output;
}

} // namespace cpx::fault
