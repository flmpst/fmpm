#ifndef FMPM_H
#define FMPM_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define FMPM_ABI_VERSION 2U

/* Opaque cgo.Handle-backed integer handles. 0 means invalid/null handle. */
typedef uint64_t fmpm_client_handle_t;
typedef uint64_t fmpm_pkg_list_handle_t;
typedef uint64_t fmpm_repo_list_handle_t;

typedef enum {
    FMPM_OK                 = 0,
    FMPM_ERR_INVALID_HANDLE = 1,
    FMPM_ERR_INVALID_ARG    = 2,
    FMPM_ERR_NOT_FOUND      = 3,
    FMPM_ERR_OUT_OF_RANGE   = 4,
    FMPM_ERR_STRUCT_SIZE    = 5,
    FMPM_ERR_IO             = 6,
    FMPM_ERR_INTERNAL       = 99
} fmpm_err_t;

/*
 * Versioned read-only package descriptor.
 * Caller MUST initialize `struct_size = sizeof(fmpm_pkg_info_t)` before calling fmpm_pkg_list_get().
 * All `const char*` pointers are borrowed from the list handle and remain valid until fmpm_pkg_list_free().
 * Caller MUST NOT free any string pointer in this struct.
 */
typedef struct {
    size_t      struct_size;
    const char *name;
    const char *version;
    const char *arch;
    const char *description;
    const char *repository;
    const char *impact;
} fmpm_pkg_info_t;

/*
 * Versioned read-only repository descriptor.
 * Caller MUST initialize `struct_size = sizeof(fmpm_repo_info_t)`.
 * All `const char*` pointers are borrowed until fmpm_repo_list_free().
 */
typedef struct {
    size_t      struct_size;
    const char *name;
    const char *url;
    int32_t     priority;
} fmpm_repo_info_t;

/*
 * Versioned read-only system status snapshot.
 * Caller MUST initialize `struct_size = sizeof(fmpm_status_t)`.
 * `offline_plan_json` is borrowed from the client handle and valid until the next
 * fmpm_client_status() call or fmpm_client_free().
 */
typedef struct {
    size_t      struct_size;
    int32_t     has_offline_plan;
    int32_t     has_interrupted_journal;
    int32_t     needs_reboot;
    const char *offline_plan_json; /* "" when no offline plan is staged */
} fmpm_status_t;

/* Install flags */
#define FMPM_INSTALL_OVERWRITE     (1U << 0)
#define FMPM_INSTALL_MANUAL        (1U << 1)
#define FMPM_INSTALL_FORCE_ONLINE  (1U << 2)
#define FMPM_INSTALL_FORCE_OFFLINE (1U << 3)

#ifndef FMPM_BUILDING_CGO

/* ABI version check */
uint32_t fmpm_abi_version(void);

/* Client lifecycle (root_dir may be NULL or "" for "/") */
fmpm_client_handle_t fmpm_client_open(const char *root_dir, fmpm_err_t *out_err);
void                 fmpm_client_free(fmpm_client_handle_t client);

/* Borrowed last error string owned by the client handle (never free; "" if no error). */
const char *fmpm_client_last_error(fmpm_client_handle_t client);

/* Repository operations */
fmpm_err_t fmpm_client_sync_repos(fmpm_client_handle_t client);
fmpm_err_t fmpm_client_list_repos(fmpm_client_handle_t client, fmpm_repo_list_handle_t *out_list);
fmpm_err_t fmpm_client_repo_add(fmpm_client_handle_t client, const char *name, const char *url, int32_t priority);
fmpm_err_t fmpm_client_repo_remove(fmpm_client_handle_t client, const char *name);

size_t     fmpm_repo_list_count(fmpm_repo_list_handle_t list);
fmpm_err_t fmpm_repo_list_get(fmpm_repo_list_handle_t list, size_t index, fmpm_repo_info_t *out_info);
void       fmpm_repo_list_free(fmpm_repo_list_handle_t list);

/* Package query operations */
fmpm_err_t fmpm_client_search_packages(fmpm_client_handle_t client, const char *query, fmpm_pkg_list_handle_t *out_list);
fmpm_err_t fmpm_client_get_package(fmpm_client_handle_t client, const char *name, fmpm_pkg_list_handle_t *out_single);
fmpm_err_t fmpm_client_list_installed(fmpm_client_handle_t client, fmpm_pkg_list_handle_t *out_list);

size_t     fmpm_pkg_list_count(fmpm_pkg_list_handle_t list);
fmpm_err_t fmpm_pkg_list_get(fmpm_pkg_list_handle_t list, size_t index, fmpm_pkg_info_t *out_info);
void       fmpm_pkg_list_free(fmpm_pkg_list_handle_t list);

/* Transaction & @sre offline update operations */
fmpm_err_t fmpm_client_install_local(
    fmpm_client_handle_t client,
    const char         **paths,
    size_t               path_count,
    uint32_t             flags
);
fmpm_err_t fmpm_client_apply_offline(fmpm_client_handle_t client);
fmpm_err_t fmpm_client_recover(fmpm_client_handle_t client);
fmpm_err_t fmpm_client_status(fmpm_client_handle_t client, fmpm_status_t *out_status);

#endif /* !FMPM_BUILDING_CGO */

#ifdef __cplusplus
}
#endif

#endif /* FMPM_H */
