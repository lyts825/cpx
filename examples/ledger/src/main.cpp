#include <charconv>
#include <cstdio>
#include <fstream>
#include <memory>
#include <string>
#include <string_view>
#include <vector>
#ifdef __wasm_atomics__
#include <thread>
#endif

#include <fmt/format.h>
#include <nlohmann/json.hpp>
#include <sqlite3.h>
#include <utf8.h>
#include <xxhash.h>
#include <zstd.h>

using namespace std::string_view_literals;
using Statement = std::unique_ptr<sqlite3_stmt, decltype(&sqlite3_finalize)>;

Statement prepare(sqlite3* db, const char* sql) {
    sqlite3_stmt* stmt = nullptr;
    sqlite3_prepare_v2(db, sql, -1, &stmt, nullptr);
    return Statement(stmt, sqlite3_finalize);
}

bool add(sqlite3* db, int amount, std::string_view note) {
    auto insert = prepare(db, "INSERT INTO entries(amount, note) VALUES (?, ?)");
    return insert
        && sqlite3_bind_int(insert.get(), 1, amount) == SQLITE_OK
        && sqlite3_bind_text(insert.get(), 2, note.data(), static_cast<int>(note.size()), SQLITE_TRANSIENT) == SQLITE_OK
        && sqlite3_step(insert.get()) == SQLITE_DONE;
}

// Keep the example's in-memory export small enough for either WASI target.
bool export_json(sqlite3* db, const char* path) {
    auto rows = prepare(db, "SELECT amount, note FROM entries ORDER BY rowid LIMIT 4097");
    if (!rows) return false;
    auto data = nlohmann::json::array();
    int rc;
    while ((rc = sqlite3_step(rows.get())) == SQLITE_ROW) {
        auto p = sqlite3_column_text(rows.get(), 1);
        int n = sqlite3_column_bytes(rows.get(), 1);
        if (!p || n > 128 || data.size() >= 4096 || !utf8::is_valid(p, p + n)) {
            fmt::print(stderr, "Export limit: 4096 rows, each note up to 128 UTF-8 bytes.\n");
            return false;
        }
        data.push_back({{"amount", sqlite3_column_int(rows.get(), 0)},
                        {"note", std::string(reinterpret_cast<const char*>(p), n)}});
    }
    if (rc != SQLITE_DONE) return false;

    const std::string json = data.dump();
    std::vector<char> bytes(ZSTD_compressBound(json.size()));
    size_t size = 0;
    auto compress = [&] {
        size = ZSTD_compress(bytes.data(), bytes.size(), json.data(), json.size(), 3);
    };
#ifdef __wasm_atomics__
    std::thread worker(compress);
#else
    compress();
#endif
    const auto checksum = XXH3_64bits(json.data(), json.size());
#ifdef __wasm_atomics__
    worker.join();
#endif
    if (ZSTD_isError(size)) return false;
    std::ofstream output(path, std::ios::binary);
    output.write(bytes.data(), static_cast<std::streamsize>(size));
    output.close();
    if (!output) return false;
    fmt::print("{} rows={} bytes={} json-xxh3={:016x}\n", path, data.size(), size, checksum);
    return true;
}

int main(int argc, char** argv) {
    const auto mode = argc == 1 ? "demo"sv : std::string_view(argv[1]);
    const bool insert = mode == "add", snapshot = mode == "snapshot" || mode == "export";
    if (!(argc == 1 || (insert && argc == 4) || (argc == 2 && (mode == "report" || snapshot)))) {
        fmt::print(stderr, "usage: ledger [add INTEGER NOTE | report | snapshot | export]\n");
        return 2;
    }
    int amount = 0;
    std::string_view note;
    if (insert) {
        std::string_view number(argv[2]);
        note = argv[3];
        const char* end = number.data() + number.size();
        auto [pos, ec] = std::from_chars(number.data(), end, amount);
        if (ec != std::errc{} || pos != end || note.empty() || note.size() > 128
            || !utf8::is_valid(note.begin(), note.end())) {
            fmt::print(stderr, "Use a signed 32-bit integer and 1 to 128 valid UTF-8 bytes.\n");
            return 2;
        }
    }

#ifdef __wasi__
    const char* store = "/store/ledger.db";
    const char* input = "file:/input/ledger.db?immutable=1";
    const char* output = "/out/ledger.json.zst";
#else
    const char* store = "ledger.db";
    const char* input = "file:ledger.db?immutable=1";
    const char* output = "ledger.json.zst";
#endif
    // immutable=1 is safe only on a closed, unchanging snapshot.
    const char* name = argc == 1 ? ":memory:" : snapshot ? input : store;
    const int flags = snapshot ? SQLITE_OPEN_READONLY | SQLITE_OPEN_URI
        : SQLITE_OPEN_READWRITE | (mode == "report" ? 0 : SQLITE_OPEN_CREATE);
    sqlite3* handle = nullptr;
    int rc = sqlite3_open_v2(name, &handle, flags, nullptr);
    std::unique_ptr<sqlite3, decltype(&sqlite3_close)> db(handle, sqlite3_close);
    auto fail = [&] {
        fmt::print(stderr, "ledger: {}. Check the database and directory permissions.\n",
                   handle ? sqlite3_errmsg(handle) : sqlite3_errstr(rc));
        return 1;
    };
    if (rc != SQLITE_OK) return fail();
    if (insert || argc == 1) {
        const char* sql = "CREATE TABLE IF NOT EXISTS entries(amount INTEGER NOT NULL, note TEXT NOT NULL)";
        if (sqlite3_exec(handle, sql, nullptr, nullptr, nullptr) != SQLITE_OK) return fail();
        if (insert) {
            if (!add(handle, amount, note)) return fail();
        } else if (!add(handle, 20, "tea") || !add(handle, 22, "bread")) {
            return fail();
        }
    }
    if (mode == "export") {
        if (export_json(handle, output)) return 0;
        fmt::print(stderr, "Cannot export snapshot. Check the input and output directories.\n");
        return 1;
    }
    auto result = prepare(handle, "SELECT count(*), coalesce(sum(amount), 0) FROM entries");
    if (!result || sqlite3_step(result.get()) != SQLITE_ROW) return fail();
    fmt::print("count={} total={}\n", sqlite3_column_int64(result.get(), 0), sqlite3_column_int64(result.get(), 1));
}
