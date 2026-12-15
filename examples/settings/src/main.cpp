#include <cpx/config.hpp>
#include <cpx/diag.hpp>
#include <cpx/store.hpp>
#include <cstdio>
#include <limits>
#ifdef _WIN32
#include <fcntl.h>
#include <io.h>
#endif

using cpx::store::database;

static cpx::result<void> save(database& db, int port, const std::string& theme, bool persist) {
    return db.transaction([&](database& tx) -> cpx::result<void> {
        auto migration = tx.migrate(1, [](database& rows, int, int) { return rows.set("saves", 0); });
        if (!migration) return migration;
        auto saves = tx.get<int>("saves");
        if (!saves) return saves.error();
        if (*saves == std::numeric_limits<int>::max()) return cpx::errc::too_large;
        return tx.batch({{"port", port}, {"theme", theme}, {"saves", *saves + int(persist)}});
    });
}

static int print(database& db) {
    auto text = db.export_json();
    if (!text) return cpx::diag::error("EXPORT_FAILED").message("Cannot export the settings.").exit(4);
#ifdef _WIN32
    _setmode(_fileno(stdout), _O_BINARY);
#endif
    return std::puts(text->c_str()) < 0 ? 4 : 0;
}

int main(int argc, char** argv) {
    cpx::config::options opt;
    opt.environment = {{"display.theme", "SETTINGS_THEME"}};
    std::string mode = "preview";
    bool json = false;
    auto fail = [&](int status, const char* code, std::string message, const char* hint) {
        auto error = cpx::diag::error(code);
        if (json) error.json();
        return error.message(message).hint(hint).exit(status);
    };
    int first = 1;
    if (argc > 1 && argv[1][0] != '-') {
        mode = argv[1];
        first = 2;
    }
    for (int i = first; i < argc; ++i) {
        std::string arg(argv[i]);
        if (arg == "--json-errors") json = true;
        else if (arg == "--file" && i + 1 < argc && mode != "snapshot") {
            opt.directory = cpx::fs::dir("input", "input");
            opt.file = argv[++i];
        } else if (mode != "snapshot" && arg == "--set" && i + 1 < argc) ++i;
        else if (mode == "snapshot" || arg.compare(0, 6, "--set=") != 0)
            return fail(2, "INVALID_OPTION", "Invalid option.", "Use --file NAME or --set KEY=VALUE.");
    }
    if (mode == "snapshot") {
        auto db = cpx::store::snapshot("settings", {"input", "input"});
        if (!db) return fail(3, "NO_SNAPSHOT", "Cannot open the snapshot.", "Supply a closed copy in input/settings.db.");
        return print(db);
    }
    if (mode != "preview" && mode != "save")
        return fail(2, "INVALID_MODE", "Unknown command.", "Use preview, save or snapshot.");
    auto config = cpx::config::load(argc, argv, opt);
    if (!config) return fail(2, "CONFIG_INVALID", config.problem(), "Check the file, directory grant and overrides.");
    auto port = config.require<int>("server.port");
    auto theme = config.require<std::string>("display.theme");
    if (!port || *port < 1 || *port > 65535)
        return fail(2, "INVALID_PORT", std::string(config.source("server.port")), "Use an integer from 1 to 65535.");
    if (!theme || (*theme != "light" && *theme != "dark"))
        return fail(2, "INVALID_THEME", std::string(config.source("display.theme")), "Choose light or dark.");

    bool persist = mode == "save";
    auto db = persist ? cpx::store::open("settings", {"store", "store"}) : cpx::store::memory();
    if (!db || !save(db, *port, *theme, persist))
        return fail(3, "STORE_UNAVAILABLE", "Cannot save the settings.", "Check the database and manage access to store.");
    return print(db);
}
