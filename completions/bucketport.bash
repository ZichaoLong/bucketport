_bucketport() {
    local cur word kind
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
    { IFS= read -r kind
      while IFS= read -r word; do COMPREPLY+=("$word"); done
    } < <(
        command bucketport __complete-bash "@$cur" "${words[@]:1:cword-1}"
    )
    if [[ ${#COMPREPLY[@]} == 1 && ( ${COMPREPLY[0]} == *: || ${COMPREPLY[0]} == */ ) ]]; then compopt -o nospace 2>/dev/null || :; fi
    if [[ $kind == local ]]; then compopt -o filenames 2>/dev/null || :; fi
}
complete -F _bucketport bucketport
