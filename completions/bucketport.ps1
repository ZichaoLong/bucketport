Register-ArgumentCompleter -Native -CommandName bucketport,bucketport.exe -ScriptBlock {
    param($wordToComplete, $commandAst, $cursorPosition)
    $prior = @()
    foreach ($element in ($commandAst.CommandElements | Select-Object -Skip 1)) {
        if ($element.Extent.EndOffset -ge $cursorPosition) { break }
        if ($element -is [System.Management.Automation.Language.StringConstantExpressionAst]) {
            $prior += $element.Value
        } else {
            $prior += $element.Extent.Text
        }
    }
    $prefix = $wordToComplete.TrimStart([char]34, [char]39)
    $items = @(& bucketport __complete "@$prefix" @prior)
    # Older PowerShell engines fall back to filenames for no results and reject
    # empty completion text. Preserve the typed token or its argument separator.
    if ($items.Count -eq 0) {
        if ($wordToComplete) { return $wordToComplete }
        return ' '
    }
    foreach ($item in $items) {
        $insert = $item
        if ($item -match '[^\w./:\\=-]') { $insert = "'" + $item.Replace("'", "''") + "'" }
        [System.Management.Automation.CompletionResult]::new($insert, $item, 'ParameterValue', $item)
    }
}
