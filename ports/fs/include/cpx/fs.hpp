#pragma once

#include <cpx/fs.h>
#include <cpx/result.hpp>
#include <algorithm>
#include <array>
#include <memory>
#ifdef _WIN32
#include <direct.h>
#endif
#include <string>
#include <string_view>
#include <vector>
#ifdef __wasi__
#include <dirent.h>
#include <wasi/api.h>
#else
#include <filesystem>
#endif

namespace cpx::fs {

enum class access { read = CPX_FS_READ, write = CPX_FS_WRITE, manage = CPX_FS_MANAGE };

namespace detail {

inline error failure(int code) {
    switch (code) {
    case EACCES: case EPERM: case EROFS: return {errc::permission_denied, code};
    case EINVAL: case ENAMETOOLONG: return {errc::invalid_argument, code};
    case ENOENT: return {errc::not_found, code};
    case EEXIST: return {errc::already_exists, code};
    default: return {errc::io_error, code};
    }
}

inline result<void> write(FILE* file, const void* data, size_t size) {
    if (!file) return failure(errno);
    const bool ok = size == 0 || fwrite(data, 1, size, file) == size;
    const int code = errno;
    if (fclose(file) && ok) return failure(errno);
    if (!ok) return failure(code);
    return {};
}

} // namespace detail

class directory {
    cpx_directory dir_;

    result<std::string> path(const std::string& name, access required) const {
        if (!dir_.level) return errc::unavailable;
        if (name.find('\0') != std::string::npos) return errc::invalid_argument;
        char file[CPX_FS_PATH_CAP];
        int rc = cpx_fs_resolve(&dir_, name.c_str(), static_cast<int>(required), file);
        if (rc) return detail::failure(rc);
        return std::string(file);
    }

    template<class T>
    result<T> read(const std::string& name, size_t limit) const {
        if (!dir_.level) return errc::unavailable;
        if (name.find('\0') != std::string::npos) return errc::invalid_argument;
        FILE* f = cpx_fs_file(&dir_, name.c_str(), 0);
        if (!f) return detail::failure(errno);
        std::unique_ptr<FILE, decltype(&fclose)> owner(f, fclose);
        T data;
        std::array<typename T::value_type, 4096> buffer;
        while (size_t n = fread(buffer.data(), 1, buffer.size(), f)) {
            if (n > limit - data.size()) return errc::too_large;
            data.insert(data.end(), buffer.begin(), buffer.begin() + n);
        }
        if (ferror(f)) return detail::failure(errno);
        return data;
    }

public:
    explicit directory(cpx_directory handle) : dir_(handle) {}
    bool available() const noexcept { return cpx_fs_available(&dir_) != 0; }
    bool allows(access requested) const noexcept {
        return dir_.level >= static_cast<int>(requested) && available();
    }
    result<std::string> read_text(const std::string& name, size_t limit = 16u << 20) const {
        return read<std::string>(name, limit);
    }
    result<std::vector<unsigned char>> read_bytes(const std::string& name, size_t limit = 16u << 20) const {
        return read<std::vector<unsigned char>>(name, limit);
    }
    result<void> write_bytes(const std::string& name, const void* data, size_t size) const {
        if (!dir_.level) return errc::unavailable;
        if ((size && !data) || name.find('\0') != std::string::npos) return errc::invalid_argument;
        return detail::write(cpx_fs_file(&dir_, name.c_str(), 1), data, size);
    }
    result<void> write_text(const std::string& name, std::string_view data) const {
        return write_bytes(name, data.data(), data.size());
    }
    result<void> mkdir(const std::string& name) const {
        auto p = path(name, access::write);
        if (!p) return p.error();
#ifdef _WIN32
        wchar_t wide[CPX_FS_PATH_CAP];
        if (!cpx_fs_wide(p->c_str(), wide) || _wmkdir(wide)) return detail::failure(errno);
#else
        if (::mkdir(p->c_str(), 0755)) return detail::failure(errno);
#endif
        return {};
    }
    result<std::vector<std::string>> list(const std::string& name = {}) const {
        if (!dir_.level) return errc::unavailable;
        auto p = name.empty() ? result<std::string>(std::string(dir_.root)) : path(name, access::read);
        if (!p) return p.error();
        std::vector<std::string> names;
#ifdef __wasi__
        DIR* d = opendir(p->c_str());
        if (!d) return detail::failure(errno);
        std::unique_ptr<DIR, decltype(&closedir)> owner(d, closedir);
        // Only names are needed. libc readdir may try an extra fstatat for
        // zero-inode entries, which can fail on a preopened mount root.
        std::array<uint8_t, 4096> buffer;
        __wasi_dircookie_t cookie = __WASI_DIRCOOKIE_START;
        for (;;) {
            size_t used = 0;
            auto rc = __wasi_fd_readdir(dirfd(d), buffer.data(), buffer.size(), cookie, &used);
            if (rc) return detail::failure(rc);
            size_t pos = 0;
            while (used - pos >= sizeof(__wasi_dirent_t)) {
                __wasi_dirent_t entry;
                memcpy(&entry, buffer.data() + pos, sizeof(entry));
                if (entry.d_namlen > used - pos - sizeof(entry)) break;
                pos += sizeof(entry);
                std::string value(reinterpret_cast<const char*>(buffer.data() + pos), entry.d_namlen);
                if (value != "." && value != "..") names.push_back(std::move(value));
                pos += entry.d_namlen;
                if (entry.d_next == cookie) return errc::invalid_data;
                cookie = entry.d_next;
            }
            if (used < buffer.size()) break;
            if (!pos) return errc::too_large;
        }
#else
        std::error_code ec;
        std::filesystem::directory_iterator it(std::filesystem::u8path(*p), ec), end;
        for (; !ec && it != end; it.increment(ec)) {
            auto value = it->path().filename().u8string();
            names.emplace_back(reinterpret_cast<const char*>(value.data()), value.size());
        }
        if (ec) return {errc::io_error, ec.value()};
#endif
        std::sort(names.begin(), names.end());
        return names;
    }

    result<void> atomic_write(const std::string& name, std::string_view data) const {
        auto dest = path(name, access::manage);
        if (!dest) return dest.error();
        for (unsigned i = 0; i < 64; ++i) {
            auto temp = path(name + ".cpx-tmp-" + std::to_string(i), access::manage);
            if (!temp) return temp.error();
#ifdef _WIN32
            wchar_t src[CPX_FS_PATH_CAP], dst[CPX_FS_PATH_CAP];
            if (!cpx_fs_wide(temp->c_str(), src) || !cpx_fs_wide(dest->c_str(), dst))
                return errc::invalid_argument;
            FILE* f = _wfopen(src, L"wbx");
#else
            FILE* f = fopen(temp->c_str(), "wbx");
#endif
            if (!f && errno == EEXIST) continue;
            if (!f) return detail::failure(errno);
            auto status = detail::write(f, data.data(), data.size());
#ifdef _WIN32
            if (status && MoveFileExW(src, dst, MOVEFILE_REPLACE_EXISTING)) return {};
            if (status) status = {errc::io_error, static_cast<int>(GetLastError())};
            _wremove(src);
#else
            if (status && !rename(temp->c_str(), dest->c_str())) return {};
            if (status) status = detail::failure(errno);
            remove(temp->c_str());
#endif
            return status;
        }
        return errc::already_exists;
    }
};

inline directory dir(const std::string& slot, const std::string& native_root = {},
                     access native_level = access::read) {
    if (slot.find('\0') != std::string::npos || native_root.find('\0') != std::string::npos)
        return directory({});
    return directory(cpx_fs_dir(slot.c_str(), native_root.c_str(), static_cast<int>(native_level)));
}

} // namespace cpx::fs
