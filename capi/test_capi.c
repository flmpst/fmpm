#include "fmpm.h"
#include <assert.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

int main(int argc, char **argv) {
    assert(fmpm_abi_version() == FMPM_ABI_VERSION);
    assert(argc >= 2);
    const char *root = argv[1];

    fmpm_err_t err = FMPM_OK;
    fmpm_client_handle_t client = fmpm_client_open(root, &err);
    assert(client != 0);
    assert(err == FMPM_OK);

    /* Add and list repository */
    assert(fmpm_client_repo_add(client, "core", "https://mirror.example.com/core", 100) == FMPM_OK);
    fmpm_repo_list_handle_t repos = 0;
    assert(fmpm_client_list_repos(client, &repos) == FMPM_OK);
    assert(fmpm_repo_list_count(repos) == 1);

    fmpm_repo_info_t rinfo;
    memset(&rinfo, 0, sizeof(rinfo));
    rinfo.struct_size = sizeof(rinfo);
    assert(fmpm_repo_list_get(repos, 0, &rinfo) == FMPM_OK);
    assert(strcmp(rinfo.name, "core") == 0);
    assert(rinfo.priority == 100);
    fmpm_repo_list_free(repos);

    /* Struct size guard */
    fmpm_status_t bad_st;
    memset(&bad_st, 0, sizeof(bad_st));
    bad_st.struct_size = 4;
    assert(fmpm_client_status(client, &bad_st) == FMPM_ERR_STRUCT_SIZE);

    /* Valid status check */
    fmpm_status_t st;
    memset(&st, 0, sizeof(st));
    st.struct_size = sizeof(st);
    assert(fmpm_client_status(client, &st) == FMPM_OK);
    assert(st.has_offline_plan == 0);
    assert(st.has_interrupted_journal == 0);
    assert(st.needs_reboot == 0);

    /* Remove repo & verify not found */
    assert(fmpm_client_repo_remove(client, "core") == FMPM_OK);
    assert(fmpm_client_repo_remove(client, "core") == FMPM_ERR_NOT_FOUND);
    assert(strlen(fmpm_client_last_error(client)) > 0);

    /* Search empty DB safely */
    fmpm_pkg_list_handle_t pkgs = 0;
    assert(fmpm_client_search_packages(client, "gcc", &pkgs) == FMPM_OK);
    assert(fmpm_pkg_list_count(pkgs) == 0);
    fmpm_pkg_list_free(pkgs);

    /* Invalid handle guard */
    assert(fmpm_client_sync_repos(0) == FMPM_ERR_INVALID_HANDLE);

    fmpm_client_free(client);
    printf("libfmpm C ABI v2 tests passed!\n");
    return 0;
}
