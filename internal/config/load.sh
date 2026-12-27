for file do
    if [ "${VERBOSE:-0}" -gt 1 ];then printf '=>> Reading %s\n' "$file" >&3;fi
    . "$file" >&3
done
