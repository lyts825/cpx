#pragma once

#include <cpx/fs.h>
#include <cpx/result.hpp>
#include <sqlite3.h>
#include <utf8.h>
#include <cmath>
#include <cstdint>
#include <limits>
#include <memory>
#include <string>
#include <string_view>
#include <type_traits>
#include <variant>
#include <vector>

namespace cpx::store {

struct options {
    std::string slot = "store";
    std::string native_root = ".";
    int busy_timeout_ms = 1000;
};

namespace detail {
inline cpx::error failure(int rc) {
    switch (rc & 255) {
    case SQLITE_OK: return {errc::ok};
    case SQLITE_AUTH: case SQLITE_PERM: case SQLITE_READONLY: return {errc::permission_denied, rc};
    case SQLITE_LOCKED: case SQLITE_BUSY: case SQLITE_CANTOPEN: return {errc::unavailable, rc};
    case SQLITE_TOOBIG: return {errc::too_large, rc};
    case SQLITE_MISMATCH: case SQLITE_CORRUPT: case SQLITE_NOTADB: return {errc::invalid_data, rc};
    default: return {errc::io_error, rc};
    }
}

inline bool key_valid(std::string_view key) {
    return !key.empty() && key.find('\0') == key.npos && utf8::is_valid(key.begin(), key.end());
}

inline std::string snapshot_uri(std::string_view name) {
    std::string uri = "file:";
    for (char c : name) {
        if (c == '%') uri += "%25";
        else if (c == '?') uri += "%3f";
        else if (c == '#') uri += "%23";
#ifdef _WIN32
        else if (c == '\\') uri += '/';
#endif
        else uri += c;
    }
    return uri + "?immutable=1";
}

using statement = std::unique_ptr<sqlite3_stmt, decltype(&sqlite3_finalize)>;

inline int initialize(sqlite3* db, bool readonly) {
    // Never add a settings table to an unrelated, nonempty database. In
    // particular, migrations must not repurpose another app's user_version.
    sqlite3_stmt* p = nullptr;
    int rc = sqlite3_prepare_v2(db, "SELECT EXISTS(SELECT 1 FROM sqlite_schema),"
        " EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='cpx_kv')", -1, &p, nullptr);
    if (rc != SQLITE_OK) return rc;
    statement check(p, sqlite3_finalize);
    rc = sqlite3_step(p);
    if (rc != SQLITE_ROW) return rc;
    bool empty = !sqlite3_column_int(p, 0);
    bool known = sqlite3_column_int(p, 1) != 0;
    check.reset();
    if (!known && (readonly || !empty)) return SQLITE_NOTADB;
    if (known) {
        rc = sqlite3_exec(db, "SELECT k,v,flag FROM cpx_kv LIMIT 0", nullptr, nullptr, nullptr);
        return rc == SQLITE_ERROR ? SQLITE_NOTADB : rc;
    }
    return sqlite3_exec(db, "CREATE TABLE IF NOT EXISTS cpx_kv("
        "k TEXT PRIMARY KEY,v NOT NULL,flag INTEGER NOT NULL CHECK(flag IN(0,1))) WITHOUT ROWID",
        nullptr, nullptr, nullptr);
}

inline int bind(sqlite3_stmt* p, int column, std::string_view text) {
    return sqlite3_bind_text64(p, column, text.empty() ? "" : text.data(), text.size(), SQLITE_TRANSIENT, SQLITE_UTF8);
}
inline result<std::string> text(sqlite3_stmt* p, int column) {
    auto data = sqlite3_column_text(p, column);
    if (!data) return errc::invalid_data;
    std::string s(reinterpret_cast<const char*>(data), sqlite3_column_bytes(p, column));
    if (!utf8::is_valid(s.begin(), s.end())) return errc::invalid_data;
    return s;
}
} // namespace detail

class value {
    friend class database;
    std::variant<std::monostate, std::int64_t, double, bool, std::string> data_;
public:
    value(bool b) : data_(b) {}
    value(const char* s) { if (s) data_ = std::string(s); }
    value(std::string s) : data_(std::move(s)) {}
    value(std::string_view s) : data_(std::string(s)) {}
    template<class T, std::enable_if_t<std::is_integral_v<T>, int> = 0>
    value(T i) {
        if constexpr (std::is_unsigned_v<T>)
            if (i > std::uint64_t(INT64_MAX)) return;
        data_ = static_cast<std::int64_t>(i);
    }
    value(double d) { if (std::isfinite(d)) data_ = d; }
};

class database {
    std::unique_ptr<sqlite3, decltype(&sqlite3_close_v2)> db_{nullptr, sqlite3_close_v2};
    cpx::error status_{errc::unavailable};
    bool readonly_ = false;

    explicit database(cpx::error e) : status_(e) {}
    database(const char* path, int flags, int timeout) {
        sqlite3* handle = nullptr;
        int rc = sqlite3_open_v2(path, &handle, flags, nullptr);
        db_.reset(handle);
        readonly_ = (flags & SQLITE_OPEN_READONLY) != 0;
        if (rc == SQLITE_OK && !readonly_ && sqlite3_db_readonly(handle, "main") != 0)
            rc = SQLITE_READONLY;
        if (rc == SQLITE_OK) rc = sqlite3_busy_timeout(handle, timeout);
        if (rc == SQLITE_OK) rc = sqlite3_db_config(handle, SQLITE_DBCONFIG_TRUSTED_SCHEMA, 0, nullptr);
        if (rc == SQLITE_OK) rc = detail::initialize(handle, readonly_);
        status_ = detail::failure(rc);
        if (rc != SQLITE_OK) db_.reset();
    }

    result<detail::statement> prepare(const char* sql, bool write = false) const {
        if (!*this) return error();
        if (write && readonly_) return errc::permission_denied;
        sqlite3_stmt* p = nullptr;
        int rc = sqlite3_prepare_v2(db_.get(), sql, -1, &p, nullptr);
        if (rc != SQLITE_OK) return detail::failure(rc);
        return detail::statement(p, sqlite3_finalize);
    }

    static result<void> execute(sqlite3_stmt* p, int rc) {
        if (rc == SQLITE_OK) rc = sqlite3_step(p);
        if (rc != SQLITE_DONE) return detail::failure(rc);
        return {};
    }

public:
    static database file(const std::string& name, const options& opt, bool immutable) {
        if (!detail::key_valid(name) || name.find('/') != name.npos || name == "." || name == ".." ||
            opt.slot.find('\0') != opt.slot.npos || opt.native_root.find('\0') != opt.native_root.npos ||
            opt.busy_timeout_ms < 0) return database({errc::invalid_argument});
        int required = immutable ? CPX_FS_READ : CPX_FS_MANAGE;
        auto dir = cpx_fs_dir(opt.slot.c_str(), opt.native_root.c_str(), required);
        if (!dir.level) return database({errc::unavailable});
        char path[CPX_FS_PATH_CAP];
        int rc = cpx_fs_resolve(&dir, (name + ".db").c_str(), required, path);
        if (rc) return database({rc == EACCES ? errc::permission_denied : errc::invalid_argument, rc});
        if (immutable)
            return database(detail::snapshot_uri(path).c_str(), SQLITE_OPEN_READONLY | SQLITE_OPEN_URI,
                            opt.busy_timeout_ms);
        return database(path, SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE, opt.busy_timeout_ms);
    }
    static database memory() { return database(":memory:", SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE, 0); }
    explicit operator bool() const noexcept { return db_ != nullptr; }
    bool read_only() const noexcept { return readonly_; }
    cpx::error error() const noexcept {
        if (!db_ && status_.code == errc::ok) return {errc::unavailable};
        return status_;
    }

    result<void> set(std::string_view key, const value& v) {
        if (!detail::key_valid(key)) return errc::invalid_argument;
        auto q = prepare("INSERT INTO cpx_kv(k,v,flag) VALUES(?1,?2,?3) "
                         "ON CONFLICT(k) DO UPDATE SET v=excluded.v,flag=excluded.flag", true);
        if (!q) return q.error();
        auto p = q->get();
        int rc = detail::bind(p, 1, key);
        if (rc != SQLITE_OK) return detail::failure(rc);
        if (auto i = std::get_if<std::int64_t>(&v.data_)) rc = sqlite3_bind_int64(p, 2, *i);
        else if (auto d = std::get_if<double>(&v.data_)) rc = sqlite3_bind_double(p, 2, *d);
        else if (auto b = std::get_if<bool>(&v.data_)) rc = sqlite3_bind_int(p, 2, *b);
        else if (auto s = std::get_if<std::string>(&v.data_)) {
            if (!utf8::is_valid(s->begin(), s->end())) return errc::invalid_data;
            rc = detail::bind(p, 2, *s);
        } else return errc::invalid_argument;
        if (rc == SQLITE_OK) rc = sqlite3_bind_int(p, 3, std::holds_alternative<bool>(v.data_));
        return execute(p, rc);
    }

    result<void> erase(std::string_view key) {
        if (!detail::key_valid(key)) return errc::invalid_argument;
        auto q = prepare("DELETE FROM cpx_kv WHERE k=?1", true);
        if (!q) return q.error();
        return execute(q->get(), detail::bind(q->get(), 1, key));
    }

    template<class T>
    result<T> get(std::string_view key) const {
        if (!detail::key_valid(key)) return errc::invalid_argument;
        auto q = prepare("SELECT v,flag FROM cpx_kv WHERE k=?1");
        if (!q) return q.error();
        auto p = q->get();
        int rc = detail::bind(p, 1, key);
        if (rc == SQLITE_OK) rc = sqlite3_step(p);
        if (rc == SQLITE_DONE) return errc::not_found;
        if (rc != SQLITE_ROW) return detail::failure(rc);
        int type = sqlite3_column_type(p, 0), flag = sqlite3_column_int(p, 1);
        if constexpr (std::is_same_v<T, std::string>) {
            if (!flag && type == SQLITE_TEXT) return detail::text(p, 0);
        } else if constexpr (std::is_same_v<T, bool>) {
            if (flag == 1 && type == SQLITE_INTEGER) {
                auto v = sqlite3_column_int64(p, 0);
                if (v == 0 || v == 1) return v != 0;
            }
        } else if constexpr (std::is_integral_v<T>) {
            if (!flag && type == SQLITE_INTEGER) {
                auto i = sqlite3_column_int64(p, 0);
                if constexpr (std::is_signed_v<T>) {
                    if (i >= std::numeric_limits<T>::min() && i <= std::numeric_limits<T>::max()) return T(i);
                } else if (i >= 0 && std::uint64_t(i) <= std::numeric_limits<T>::max()) return T(i);
            }
        } else {
            static_assert(std::is_floating_point_v<T>, "expected string, boolean or number");
            if (!flag && type == SQLITE_FLOAT) {
                double d = sqlite3_column_double(p, 0);
                if (std::isfinite(d) && std::abs(d) <= std::numeric_limits<T>::max()) return T(d);
            }
        }
        return errc::invalid_data;
    }

    template<class F>
    result<void> transaction(F&& change) {
        if (!*this) return error();
        if (readonly_) return errc::permission_denied;
        auto exec = [&](const char* sql) {
            return sqlite3_exec(db_.get(), sql, nullptr, nullptr, nullptr);
        };
        // SQLite rolls back to the most recent matching name, including for
        // nested batches. The guard also covers a native exception.
        int rc = exec("SAVEPOINT cpx_write");
        if (rc != SQLITE_OK) return detail::failure(rc);
        struct guard {
            sqlite3* db;
            ~guard() {
                if (db) sqlite3_exec(db, "ROLLBACK TO cpx_write; RELEASE cpx_write", nullptr, nullptr, nullptr);
            }
        } rollback{db_.get()};
        result<void> changed = change(*this);
        if (!changed) return changed;
        rc = exec("RELEASE cpx_write");
        if (rc == SQLITE_OK) rollback.db = nullptr;
        return detail::failure(rc);
    }

    result<void> batch(const std::vector<std::pair<std::string, value>>& items) {
        return transaction([&](database& db) -> result<void> {
            for (auto& pair : items) {
                auto r = db.set(pair.first, pair.second);
                if (!r) return r;
            }
            return {};
        });
    }

    result<int> version() const {
        auto q = prepare("PRAGMA user_version");
        if (!q) return q.error();
        int rc = sqlite3_step(q->get());
        if (rc != SQLITE_ROW) return detail::failure(rc);
        return sqlite3_column_int(q->get(), 0);
    }

    template<class F>
    result<void> migrate(int target, F&& change) {
        if (target < 0) return errc::invalid_argument;
        return transaction([&](database& db) -> result<void> {
            auto current = db.version();
            if (!current) return current.error();
            if (*current > target || *current < 0) return errc::invalid_argument;
            if (*current == target) return {};
            result<void> changed = change(db, *current, target);
            if (!changed) return changed;
            auto sql = "PRAGMA user_version=" + std::to_string(target);
            return detail::failure(sqlite3_exec(db_.get(), sql.c_str(), nullptr, nullptr, nullptr));
        });
    }

    result<std::string> export_json() const {
        auto q = prepare("SELECT json_quote(k), CASE WHEN flag=0 THEN json_quote(v) "
                         "WHEN v=1 THEN 'true' ELSE 'false' END FROM cpx_kv ORDER BY k");
        if (!q) return q.error();
        std::string out = "{";
        int rc;
        while ((rc = sqlite3_step(q->get())) == SQLITE_ROW) {
            auto key = detail::text(q->get(), 0);
            auto val = detail::text(q->get(), 1);
            if (!key || !val) return errc::invalid_data;
            if (out.size() > 1) out += ',';
            out += *key;
            out += ':';
            out += *val;
        }
        if (rc != SQLITE_DONE) return detail::failure(rc);
        out += '}';
        return out;
    }
};

inline database memory() { return database::memory(); }
inline database open(const std::string& name, const options& opt = {}) {
    return database::file(name, opt, false);
}
// The caller must pass a closed, unchanging copy with no outstanding journal.
inline database snapshot(const std::string& name, const options& opt = {"input", "."}) {
    return database::file(name, opt, true);
}

} // namespace cpx::store
