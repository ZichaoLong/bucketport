_bucketport() {
    local cur word
    local -a words
    local cword
    if declare -F _get_comp_words_by_ref >/dev/null; then
        _get_comp_words_by_ref -n '=:' cur words cword
    else
        words=("${COMP_WORDS[@]}")
        cword=$COMP_CWORD
        cur=${words[cword]}
    fi
    COMPREPLY=()
    while IFS= read -r word; do COMPREPLY+=("$word"); done < <(
        command bucketport __complete "@$cur" "${words[@]:1:cword-1}"
    )
    compopt -o filenames 2>/dev/null || :
}
complete -F _bucketport bucketport
