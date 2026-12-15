#pragma once

#include <cpx/embed.h>
#include <cpx/result.hpp>
#include <string>
#include <string_view>
#include <vector>

namespace cpx::embed {

struct catalog {
    const cpx_asset* begin() const noexcept { return cpx_asset_index; }
    const cpx_asset* end() const noexcept { return begin() + size(); }
    size_t size() const noexcept { return cpx_embed_count(); }
};

inline catalog entries() noexcept { return {}; }

inline const cpx_asset* find(std::string_view name) noexcept {
    for (auto& asset : entries())
        if (name == asset.name) return &asset;
    return nullptr;
}

template<class Container>
result<Container> read(std::string_view name) {
    static_assert(sizeof(typename Container::value_type) == 1);
    auto asset = find(name);
    if (!asset) return errc::not_found;
    Container value;
    value.resize(asset->size);
    if (!cpx_embed_read(asset, value.data(), value.size())) return errc::invalid_data;
    return value;
}

inline result<std::string> text(std::string_view name) {
    return read<std::string>(name);
}

inline result<std::vector<unsigned char>> bytes(std::string_view name) {
    return read<std::vector<unsigned char>>(name);
}

} // namespace cpx::embed
